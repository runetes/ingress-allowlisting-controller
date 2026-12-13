package schemacheck_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"

	"github.com/runetes/ingress-allowlisting-controller/pkg/schemacheck"
	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// widgetDoc is the OpenAPI v3 document of example.com/v1, in the shapes the Kubernetes API server
// serves: $ref, allOf around a $ref, additionalProperties, int-or-string, free-form objects.
const widgetDoc = `{
  "openapi": "3.0.0",
  "components": {"schemas": {
    "com.example.v1.Widget": {
      "type": "object",
      "x-kubernetes-group-version-kind": [{"group": "example.com", "kind": "Widget", "version": "v1"}],
      "properties": {
        "apiVersion": {"type": "string"},
        "kind": {"type": "string"},
        "metadata": {"allOf": [{"$ref": "#/components/schemas/com.example.v1.Meta"}], "default": {}},
        "spec": {"$ref": "#/components/schemas/com.example.v1.WidgetSpec"}
      }
    },
    "com.example.v1.Meta": {
      "type": "object",
      "properties": {
        "name": {"type": "string"},
        "annotations": {"type": "object", "additionalProperties": {"type": "string"}}
      }
    },
    "com.example.v1.WidgetSpec": {
      "type": "object",
      "properties": {
        "replicas": {"type": "integer", "format": "int32"},
        "ratio": {"type": "number"},
        "paused": {"type": "boolean"},
        "type": {"type": "string"},
        "port": {"x-kubernetes-int-or-string": true, "anyOf": [{"type": "integer"}, {"type": "string"}]},
        "sourceRanges": {"type": "array", "items": {"type": "string"}},
        "rules": {"type": "array", "items": {"$ref": "#/components/schemas/com.example.v1.Rule"}},
        "raw": {"type": "object", "x-kubernetes-preserve-unknown-fields": true},
        "free": {"type": "object"}
      }
    },
    "com.example.v1.Rule": {
      "type": "object",
      "properties": {"host": {"type": "string"}, "http": {"type": "object", "properties": {"paths": {"type": "array", "items": {"type": "string"}}}}}
    },
    "com.example.v1.WidgetList": {
      "type": "object",
      "x-kubernetes-group-version-kind": [{"group": "example.com", "kind": "WidgetList", "version": "v1"}],
      "properties": {"items": {"type": "array", "items": {"$ref": "#/components/schemas/com.example.v1.Widget"}}}
    }
  }}
}`

var widget = schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Widget"}

// fakeAPI serves the documents of an API server: Paths, and Schema per group version.
type fakeAPI struct {
	docs        map[string]string // "apis/example.com/v1" -> document
	err         error
	gate        chan struct{} // when set, Paths waits for it to be closed: a slow API server
	pathsCalls  atomic.Int32
	schemaCalls atomic.Int32
}

func (f *fakeAPI) Paths() (map[string]openapi.GroupVersion, error) {
	f.pathsCalls.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]openapi.GroupVersion{}
	for p := range f.docs {
		out[p] = fakeGroupVersion{api: f, path: p}
	}
	return out, nil
}

type fakeGroupVersion struct {
	api  *fakeAPI
	path string
}

func (g fakeGroupVersion) Schema(contentType string) ([]byte, error) {
	g.api.schemaCalls.Add(1)
	if contentType != "application/json" {
		return nil, errors.New("only JSON")
	}
	return []byte(g.api.docs[g.path]), nil
}

func (g fakeGroupVersion) ServerRelativeURL() string { return "/openapi/v3/" + g.path + "?hash=1" }

func widgetSchema(t *testing.T) *schemacheck.Schema {
	t.Helper()
	l := schemacheck.NewLoader(&fakeAPI{docs: map[string]string{"apis/example.com/v1": widgetDoc}}, time.Minute)
	s, err := l.Schema(context.Background(), widget)
	require.NoError(t, err)
	require.NotNil(t, s)
	return s
}

// tree decodes a JSON tree like the controller does: numbers are float64.
func tree(t *testing.T, src string) any {
	t.Helper()
	var v any
	require.NoError(t, json.Unmarshal([]byte(src), &v))
	return v
}

// typer says every string is an expression of a fixed type: strings in the tests are the type name.
func typer(expr string) template.Type { return template.Type(expr) }

func problems(t *testing.T, src string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, v := range widgetSchema(t).Check(tree(t, src), typer) {
		got[v.Path] = v.Message
	}
	return got
}

func TestLoaderFindsTheKindOfAGroupVersion(t *testing.T) {
	api := &fakeAPI{docs: map[string]string{"apis/example.com/v1": widgetDoc}}
	l := schemacheck.NewLoader(api, time.Minute)

	s, err := l.Schema(context.Background(), widget)
	require.NoError(t, err)
	assert.NotNil(t, s)

	s, err = l.Schema(context.Background(), schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Gadget"})
	require.NoError(t, err)
	assert.Nil(t, s, "a kind the server does not serve has no schema, which is not an error")

	s, err = l.Schema(context.Background(), schema.GroupVersionKind{Group: "other.example.com", Version: "v1", Kind: "Widget"})
	require.NoError(t, err)
	assert.Nil(t, s, "a group version the server does not serve has no schema")
}

func TestLoaderReadsTheCoreGroupFromApi(t *testing.T) {
	api := &fakeAPI{docs: map[string]string{"api/v1": widgetDoc}}
	l := schemacheck.NewLoader(api, time.Minute)
	// widgetDoc describes example.com, so only the path lookup matters here: the core group is
	// not found under apis/.
	s, err := l.Schema(context.Background(), schema.GroupVersionKind{Version: "v1", Kind: "Widget"})
	require.NoError(t, err)
	assert.Nil(t, s, "the kind of the document is in example.com, not in the core group")
	assert.EqualValues(t, 1, api.schemaCalls.Load(), "api/v1 was the document read")
}

func TestLoaderKeepsTheDocumentsForTheTTL(t *testing.T) {
	api := &fakeAPI{docs: map[string]string{"apis/example.com/v1": widgetDoc}}
	l := schemacheck.NewLoader(api, time.Hour)
	for range 5 {
		_, err := l.Schema(context.Background(), widget)
		require.NoError(t, err)
	}
	assert.EqualValues(t, 1, api.pathsCalls.Load())
	assert.EqualValues(t, 1, api.schemaCalls.Load())

	l = schemacheck.NewLoader(api, time.Nanosecond)
	for range 3 {
		_, err := l.Schema(context.Background(), widget)
		require.NoError(t, err)
	}
	assert.EqualValues(t, 1+3, api.pathsCalls.Load(), "the paths are listed again once the TTL is over")
	assert.EqualValues(t, 1+1, api.schemaCalls.Load(), "the document is read again only when its URL (its hash) changed")
}

func TestLoaderReportsAnUnreachableServer(t *testing.T) {
	l := schemacheck.NewLoader(&fakeAPI{err: errors.New("connection refused")}, time.Minute)
	s, err := l.Schema(context.Background(), widget)
	require.Error(t, err)
	assert.Nil(t, s)
	assert.Contains(t, err.Error(), "connection refused")
}

func TestCheckAcceptsAValidPatch(t *testing.T) {
	assert.Empty(t, problems(t, `{
	  "apiVersion": "string", "kind": "string",
	  "metadata": {"annotations": {"a": "string"}},
	  "spec": {
	    "replicas": 3, "ratio": 0.5, "paused": true, "type": "string", "port": 80,
	    "sourceRanges": "list", "rules": [{"host": "string", "http": {"paths": ["string"]}}],
	    "raw": {"anything": {"at": ["all"]}}, "free": {"x": 1}
	  }
	}`))
}

func TestCheckRejectsAnUnknownField(t *testing.T) {
	got := problems(t, `{"spec": {"replicas": 1, "sourceRange": "list", "rules": [{"hots": "string"}]}}`)

	require.Contains(t, got, "spec.sourceRange")
	assert.Contains(t, got["spec.sourceRange"], "unknown field")
	assert.Contains(t, got["spec.sourceRange"], "sourceRanges", "the known fields are listed")
	require.Contains(t, got, "spec.rules[0].hots", "a field of a list item, with its index")
	assert.Len(t, got, 2)
}

func TestCheckRejectsAWrongLiteralType(t *testing.T) {
	got := problems(t, `{"spec": {"replicas": 1.5, "paused": 1, "ratio": true, "type": 7, "sourceRanges": {"a": 1}, "rules": "x"}}`)

	assert.Contains(t, got["spec.replicas"], "integer", "1.5 is not an integer")
	assert.Contains(t, got["spec.paused"], "boolean")
	assert.Contains(t, got, "spec.type", "a number in a string field")
	assert.Contains(t, got, "spec.ratio", "a boolean in a number field")
	assert.Contains(t, got, "spec.sourceRanges", "an object where a list goes")
	assert.NotContains(t, got, "spec.rules", `"x" is an expression: the engine types it, here as unknown`)
}

func TestCheckComparesTheTypeOfAnExpressionWithTheSchema(t *testing.T) {
	got := problems(t, `{"spec": {
	  "replicas": "string", "type": "int", "paused": "bool", "ratio": "int", "port": "list",
	  "sourceRanges": "string", "rules": "map"
	}}`)

	assert.Contains(t, got["spec.replicas"], "string", "a string expression in an integer field")
	assert.Contains(t, got["spec.replicas"], "integer")
	assert.Contains(t, got, "spec.type", "an int expression in a string field")
	assert.NotContains(t, got, "spec.paused")
	assert.NotContains(t, got, "spec.ratio", "an int fits a number")
	assert.Contains(t, got, "spec.port", "a list fits neither an integer nor a string")
	assert.Contains(t, got, "spec.sourceRanges")
	assert.Contains(t, got, "spec.rules", "a map where a list goes")

	got = problems(t, `{"spec": {"replicas": "dyn", "type": "dyn", "port": "string", "ratio": "double", "sourceRanges": "list", "raw": "map"}}`)
	assert.Empty(t, got, "dyn is never refused, an int-or-string takes both, a list expression fills a list")
}

func TestCheckAcceptsNull(t *testing.T) {
	assert.Empty(t, problems(t, `{"spec": {"replicas": null, "type": "null"}}`), "null removes a field")
}

func TestCheckStopsAtTheDepthOfARecursiveSchema(t *testing.T) {
	doc := `{"components": {"schemas": {"x.Node": {
	  "type": "object",
	  "x-kubernetes-group-version-kind": [{"group": "example.com", "kind": "Node", "version": "v1"}],
	  "properties": {"next": {"$ref": "#/components/schemas/x.Node"}, "name": {"type": "string"}}}}}}`
	l := schemacheck.NewLoader(&fakeAPI{docs: map[string]string{"apis/example.com/v1": doc}}, time.Minute)
	s, err := l.Schema(context.Background(), schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Node"})
	require.NoError(t, err)
	got := s.Check(tree(t, `{"next": {"next": {"name": 1}}}`), typer)
	require.Len(t, got, 1)
	assert.Equal(t, "next.next.name", got[0].Path)
}
