package schemacheck

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/runetes/ingress-allowlisting-controller/pkg/template"
)

// Schema is the schema of one kind.
type Schema struct {
	doc  *document
	root map[string]any
}

// Violation is one place where a tree does not fit its schema.
type Violation struct {
	// Path locates the value in the tree: spec.rules[0].host.
	Path string
	// Message says what is wrong.
	Message string
}

// Typer returns the static type of the expression a string of the tree holds: every string of a
// patch or template is a CEL expression. template.TypeDyn, or a type it does not know, is never
// refused.
type Typer func(expr string) template.Type

// Check compares tree, a decoded JSON object, with the schema. It reports:
//
//   - a field the schema does not have (unless the schema is free-form or preserves unknown fields),
//   - a literal of another type than the schema's (a number in a string field, 1.5 for an integer),
//   - an expression whose static type cannot fit the field (a string expression for an integer).
//
// It does not check required fields: a patch sets only some of them. Violations are ordered by path.
func (s *Schema) Check(tree any, typeOf Typer) []Violation {
	c := &checker{doc: s.doc, typeOf: typeOf}
	c.walk("", s.root, tree)
	slices.SortStableFunc(c.out, func(a, b Violation) int { return strings.Compare(a.Path, b.Path) })
	return c.out
}

type checker struct {
	doc    *document
	typeOf Typer
	out    []Violation
}

func (c *checker) add(path, format string, args ...any) {
	c.out = append(c.out, Violation{Path: path, Message: fmt.Sprintf(format, args...)})
}

func (c *checker) walk(path string, node map[string]any, v any) {
	node = c.doc.resolve(node)
	switch x := v.(type) {
	case map[string]any:
		c.object(path, node, x)
	case []any:
		c.list(path, node, x)
	case string:
		c.expression(path, node, x)
	case float64:
		c.number(path, node, x)
	case bool:
		if t := schemaType(node); intOrString(node) || t != "" && t != "boolean" {
			c.add(path, "a boolean, but the schema wants %s", describe(node))
		}
	}
}

func (c *checker) object(path string, node map[string]any, tree map[string]any) {
	if t := schemaType(node); t != "" && t != "object" || intOrString(node) {
		c.add(path, "an object, but the schema wants %s", describe(node))
		return
	}
	props, _ := node["properties"].(map[string]any)
	if preserved, _ := node["x-kubernetes-preserve-unknown-fields"].(bool); preserved && len(props) == 0 {
		return
	}
	extra := node["additionalProperties"]
	if props == nil && extra == nil {
		return // free-form: the schema says nothing about the fields
	}
	for _, key := range sortedKeys(tree) {
		child := join(path, key)
		if p, ok := props[key].(map[string]any); ok {
			c.walk(child, p, tree[key])
			continue
		}
		switch e := extra.(type) {
		case map[string]any:
			c.walk(child, e, tree[key])
		case bool:
			if !e {
				c.unknown(child, key, props)
			}
		default:
			if preserved, _ := node["x-kubernetes-preserve-unknown-fields"].(bool); !preserved {
				c.unknown(child, key, props)
			}
		}
	}
}

func (c *checker) unknown(path, key string, props map[string]any) {
	known := sortedKeys(props)
	if len(known) > maxListed {
		known = append(known[:maxListed], "...")
	}
	c.add(path, "unknown field %q, the schema has: %s", key, strings.Join(known, ", "))
}

// maxListed bounds the known fields an unknown-field message lists.
const maxListed = 12

func (c *checker) list(path string, node map[string]any, items []any) {
	if t := schemaType(node); t != "" && t != "array" || intOrString(node) {
		c.add(path, "a list, but the schema wants %s", describe(node))
		return
	}
	item, ok := node["items"].(map[string]any)
	if !ok {
		return
	}
	for i, it := range items {
		c.walk(fmt.Sprintf("%s[%d]", path, i), item, it)
	}
}

func (c *checker) number(path string, node map[string]any, n float64) {
	switch t := schemaType(node); {
	case intOrString(node), t == "", t == "number":
	case t == "integer":
		if n != math.Trunc(n) {
			c.add(path, "%v is not an integer", n)
		}
	default:
		c.add(path, "a number, but the schema wants %s", describe(node))
	}
}

// expression compares the static type of an expression with the field.
func (c *checker) expression(path string, node map[string]any, expr string) {
	t := c.typeOf(expr)
	if t == template.TypeNull || t == template.TypeDyn || !known(t) {
		return
	}
	want := schemaType(node)
	ok := true
	switch {
	case intOrString(node):
		ok = t == template.TypeInt || t == template.TypeUint || t == template.TypeString
	case want == "string":
		ok = t == template.TypeString
	case want == "integer":
		ok = t == template.TypeInt || t == template.TypeUint || t == template.TypeDouble
	case want == "number":
		ok = t == template.TypeInt || t == template.TypeUint || t == template.TypeDouble
	case want == "boolean":
		ok = t == template.TypeBool
	case want == "array":
		ok = t == template.TypeList
	case want == "object":
		ok = t == template.TypeMap
	}
	if !ok {
		c.add(path, "the expression %q evaluates to a %s, but the schema wants %s", expr, t, describe(node))
	}
}

func known(t template.Type) bool {
	switch t {
	case template.TypeString, template.TypeInt, template.TypeUint, template.TypeDouble, template.TypeBool, template.TypeList, template.TypeMap:
		return true
	}
	return false
}

func schemaType(node map[string]any) string {
	t, _ := node["type"].(string)
	return t
}

func intOrString(node map[string]any) bool {
	b, _ := node["x-kubernetes-int-or-string"].(bool)
	return b
}

func describe(node map[string]any) string {
	if intOrString(node) {
		return "integer or string"
	}
	if t := schemaType(node); t != "" {
		return t
	}
	return "another type"
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
