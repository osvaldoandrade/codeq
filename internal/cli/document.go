package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

const (
	// deepest is how many collections a document can have within each other, and largest
	// how many values. Without that a few lines of YAML, whose aliases point at each
	// other, would be a document without an end.
	deepest = 100
	largest = 1_000_000
)

// documents returns the documents in a file of JSON or YAML, all of them as JSON. The
// numbers keep their digits.
func documents(content []byte) ([][]byte, error) {
	// Not every JSON is YAML: the two write an emoji by its number in another way.
	if found, err := eachAsJSON(nextJSON(content)); err == nil {
		return found, nil
	}
	return eachAsJSON(nextYAML(content))
}

// eachAsJSON returns the JSON of the documents that next returns, up to the end.
func eachAsJSON(next func() (*yaml.Node, error)) ([][]byte, error) {
	var found [][]byte
	for {
		node, err := next()
		if errors.Is(err, io.EOF) {
			return found, nil
		}
		w := jsonWriter{left: largest}
		if err == nil && !isEmpty(node) {
			err = w.value(node, 0)
		}
		if err != nil {
			return nil, fmt.Errorf("document %d: %w", len(found)+1, err)
		}
		if w.out.Len() > 0 {
			found = append(found, w.out.Bytes())
		}
	}
}

func nextYAML(content []byte) func() (*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	return func() (*yaml.Node, error) {
		var node yaml.Node
		err := decoder.Decode(&node)
		return &node, err
	}
}

func nextJSON(content []byte) func() (*yaml.Node, error) {
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.UseNumber()
	return func() (*yaml.Node, error) { return nextNode(decoder) }
}

// isEmpty reports whether a document has nothing between its separators.
func isEmpty(n *yaml.Node) bool {
	return n.IsZero() || n.Kind == yaml.DocumentNode && len(n.Content) == 1 && n.Content[0].ShortTag() == tagNull
}

// jsonWriter writes YAML as JSON.
type jsonWriter struct {
	out  bytes.Buffer
	left int
}

func (w *jsonWriter) value(n *yaml.Node, depth int) error {
	if w.left--; depth > deepest || w.left < 0 {
		return at(n, "the document is too deep or too large")
	}
	switch n.Kind {
	case yaml.DocumentNode:
		return w.value(n.Content[0], depth)
	case yaml.AliasNode:
		return w.value(n.Alias, depth+1)
	case yaml.MappingNode:
		return w.object(n, depth)
	case yaml.SequenceNode:
		return w.array(n, depth)
	default:
		return w.scalar(n)
	}
}

func (w *jsonWriter) object(n *yaml.Node, depth int) error {
	seen := map[string]bool{}
	w.out.WriteByte('{')
	for i := 0; i < len(n.Content); i += 2 {
		key := n.Content[i]
		switch {
		case key.ShortTag() == "!!merge":
			return at(key, "a merge of YAML (<<) cannot be used here")
		case key.ShortTag() != tagText:
			return at(key, "the name of a field has to be a text")
		case seen[key.Value]:
			return at(key, "%s is there twice", key.Value)
		}
		seen[key.Value] = true
		if i > 0 {
			w.out.WriteByte(',')
		}
		w.text(key.Value)
		w.out.WriteByte(':')
		if err := w.value(n.Content[i+1], depth+1); err != nil {
			return err
		}
	}
	w.out.WriteByte('}')
	return nil
}

func (w *jsonWriter) array(n *yaml.Node, depth int) error {
	w.out.WriteByte('[')
	for i, item := range n.Content {
		if i > 0 {
			w.out.WriteByte(',')
		}
		if err := w.value(item, depth+1); err != nil {
			return err
		}
	}
	w.out.WriteByte(']')
	return nil
}

func (w *jsonWriter) scalar(n *yaml.Node) error {
	switch n.ShortTag() {
	case tagText, "!!timestamp": // JSON has no times
		w.text(n.Value)
		return nil
	case "!!int", "!!float":
		if json.Valid([]byte(n.Value)) {
			w.out.WriteString(n.Value) // with all of its digits
			return nil
		}
	case "!!bool", tagNull:
	default:
		return at(n, "a value with the tag %s cannot be used here", n.Tag)
	}
	var v any
	if err := n.Decode(&v); err != nil {
		return at(n, "%v", err)
	}
	text, err := json.Marshal(v)
	if err != nil { // .inf and .nan
		return at(n, "%s has no JSON", n.Value)
	}
	w.out.Write(text)
	return nil
}

func (w *jsonWriter) text(s string) {
	w.out.WriteString(`"` + inJSON(s) + `"`)
}

// at returns an error with the line of a value, which one from JSON does not have.
func at(n *yaml.Node, format string, args ...any) error {
	text := fmt.Sprintf(format, args...)
	if n.Line == 0 {
		return errors.New(text)
	}
	return fmt.Errorf("line %d: %s", n.Line, text)
}
