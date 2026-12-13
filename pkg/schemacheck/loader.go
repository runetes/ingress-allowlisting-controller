// Package schemacheck checks a tree of values against the OpenAPI v3 schema the API server serves
// for a kind, built-in or custom: unknown fields and values of the wrong type. It is the static half
// of the admission webhook of the AllowListPatch and AllowListGenerate kinds; the API server's own
// dry-run says the rest.
package schemacheck

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"
)

// failureTTL is how long a failed listing of the documents is remembered: an API server that does
// not answer is not asked again by every admission, each waiting for its own timeout.
const failureTTL = 10 * time.Second

// Loader reads the OpenAPI v3 documents of the API server and keeps them. A document is read again
// only when the server says it changed (its URL carries a hash), and the paths are listed again once
// the TTL is over, so a CRD installed later is found within the TTL. It is safe for concurrent use.
//
// The calls to the API server hold no lock and cannot be cancelled by the client, so each runs once
// at a time in a goroutine of its own that the callers wait for with their own context: a slow API
// server delays a caller up to its deadline, never the others for longer.
type Loader struct {
	client openapi.Client
	ttl    time.Duration

	mu       sync.Mutex
	listed   time.Time
	paths    map[string]openapi.GroupVersion
	failure  error
	failedAt time.Time
	docs     map[string]*document // by server relative URL
	slowDocs map[string]time.Time // documents not served in time, by URL, and when
	inflight map[string]*call
}

// call is one request to the API server that callers wait for together.
type call struct {
	done chan struct{}
	val  any
	err  error
}

// NewLoader returns a Loader that lists the paths of client at most once per ttl.
func NewLoader(client openapi.Client, ttl time.Duration) *Loader {
	return &Loader{client: client, ttl: ttl, docs: map[string]*document{}, slowDocs: map[string]time.Time{}, inflight: map[string]*call{}}
}

// document is one OpenAPI v3 document: the schemas of the kinds of one group version.
type document struct {
	schemas map[string]any
}

// Schema returns the schema of gvk, or nil when the API server serves no such kind (a CRD that is
// not installed yet): that is not an error, a patch or generate object may name it before it exists.
// An error means the schemas could not be read, or not before ctx ended.
func (l *Loader) Schema(ctx context.Context, gvk schema.GroupVersionKind) (*Schema, error) {
	doc, err := l.document(ctx, gvk.GroupVersion())
	if err != nil || doc == nil {
		return nil, err
	}
	root := doc.find(gvk)
	if root == nil {
		return nil, nil
	}
	return &Schema{doc: doc, root: root}, nil
}

// do runs fn once for all the callers of key at the same time, and waits for it until ctx ends.
func (l *Loader) do(ctx context.Context, key string, fn func() (any, error)) (any, error) {
	l.mu.Lock()
	c, running := l.inflight[key]
	if !running {
		c = &call{done: make(chan struct{})}
		l.inflight[key] = c
		go func() {
			c.val, c.err = fn()
			l.mu.Lock()
			delete(l.inflight, key)
			l.mu.Unlock()
			close(c.done)
		}()
	}
	l.mu.Unlock()
	select {
	case <-c.done:
		return c.val, c.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *Loader) pathList(ctx context.Context) (map[string]openapi.GroupVersion, error) {
	l.mu.Lock()
	paths, fresh := l.paths, l.paths != nil && time.Since(l.listed) < l.ttl
	failure := l.failure
	recentlyFailed := failure != nil && time.Since(l.failedAt) < failureTTL
	l.mu.Unlock()
	switch {
	case fresh:
		return paths, nil
	case recentlyFailed:
		return l.stale(paths, failure)
	}
	_, err := l.do(ctx, "paths", func() (any, error) {
		listed, err := l.client.Paths()
		l.mu.Lock()
		defer l.mu.Unlock()
		if err != nil {
			l.failure, l.failedAt = fmt.Errorf("list the OpenAPI documents: %w", err), time.Now()
			return nil, l.failure
		}
		l.paths, l.listed, l.failure = listed, time.Now(), nil
		return nil, nil
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil {
		return l.paths, nil
	}
	// A caller that stopped waiting says nothing of the server: the request goes on and fills the
	// cache for the next one. Only a failure of the request itself is remembered (see above).
	return l.stale(l.paths, err)
}

// stale is what the last listing said, when there was one: a server that cannot be asked now still
// served those documents a short while ago.
func (l *Loader) stale(paths map[string]openapi.GroupVersion, err error) (map[string]openapi.GroupVersion, error) {
	if paths != nil {
		return paths, nil
	}
	return nil, err
}

func (l *Loader) document(ctx context.Context, gv schema.GroupVersion) (*document, error) {
	paths, err := l.pathList(ctx)
	if err != nil {
		return nil, err
	}
	path := "apis/" + gv.String()
	if gv.Group == "" {
		path = "api/" + gv.Version
	}
	gvDoc, ok := paths[path]
	if !ok {
		return nil, nil
	}
	url := gvDoc.ServerRelativeURL()
	l.mu.Lock()
	doc, known := l.docs[url]
	slowAt, slow := l.slowDocs[url]
	l.mu.Unlock()
	if known {
		return doc, nil
	}
	if slow && time.Since(slowAt) < failureTTL {
		return nil, fmt.Errorf("read the OpenAPI document of %s: the last attempt failed", gv)
	}
	v, err := l.do(ctx, "document|"+url, func() (any, error) {
		raw, err := gvDoc.Schema(runtime.ContentTypeJSON)
		if err != nil {
			l.mu.Lock()
			l.slowDocs[url] = time.Now() // the request failed: not asked again for a moment
			l.mu.Unlock()
			return nil, fmt.Errorf("read the OpenAPI document of %s: %w", gv, err)
		}
		var parsed struct {
			Components struct {
				Schemas map[string]any `json:"schemas"`
			} `json:"components"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("decode the OpenAPI document of %s: %w", gv, err)
		}
		doc := &document{schemas: parsed.Components.Schemas}
		l.mu.Lock()
		defer l.mu.Unlock()
		// Documents of an older hash are of no use any more.
		for u := range l.docs {
			if strings.HasPrefix(u, strings.SplitN(url, "?", 2)[0]+"?") {
				delete(l.docs, u)
			}
		}
		l.docs[url] = doc
		return doc, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*document), nil
}

// find is the schema that describes gvk, through its x-kubernetes-group-version-kind.
func (d *document) find(gvk schema.GroupVersionKind) map[string]any {
	for _, s := range d.schemas {
		node, ok := s.(map[string]any)
		if !ok {
			continue
		}
		kinds, _ := node["x-kubernetes-group-version-kind"].([]any)
		for _, k := range kinds {
			m, _ := k.(map[string]any)
			if m["group"] == gvk.Group && m["version"] == gvk.Version && m["kind"] == gvk.Kind {
				return node
			}
		}
	}
	return nil
}

const refPrefix = "#/components/schemas/"

// resolve follows $ref and allOf until the node describes a type itself. A cycle of references
// that never reaches one ends at maxRefDepth.
func (d *document) resolve(node map[string]any) map[string]any {
	for range maxRefDepth {
		if ref, ok := node["$ref"].(string); ok {
			target, ok := d.schemas[strings.TrimPrefix(ref, refPrefix)].(map[string]any)
			if !ok {
				return map[string]any{}
			}
			node = target
			continue
		}
		all, ok := node["allOf"].([]any)
		if !ok || len(all) == 0 {
			return node
		}
		first, ok := all[0].(map[string]any)
		if !ok {
			return node
		}
		merged := map[string]any{}
		for k, v := range d.resolve(first) {
			merged[k] = v
		}
		for k, v := range node {
			if k != "allOf" && k != "default" && k != "description" {
				merged[k] = v
			}
		}
		return merged
	}
	return map[string]any{}
}

const maxRefDepth = 16
