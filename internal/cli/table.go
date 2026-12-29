package cli

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// table writes rows of text in columns. It does not cut anything off, so the last column
// is the place for a long text.
type table struct {
	out    io.Writer
	rows   [][]string
	widths []int
}

func newTable(out io.Writer, head ...string) *table {
	return &table{out: out, rows: [][]string{head}}
}

func (t *table) add(cells ...string) { t.rows = append(t.rows, cells) }

// flush writes the rows that were added since the last time. A column stays at least as
// wide as it was.
func (t *table) flush() error {
	for _, row := range t.rows {
		for i := range row {
			row[i] = orDash(printable(row[i]))
			if i == len(t.widths) {
				t.widths = append(t.widths, 0)
			}
			t.widths[i] = max(t.widths[i], utf8.RuneCountInString(row[i]))
		}
	}
	var out bytes.Buffer
	for _, row := range t.rows {
		for i, cell := range row {
			out.WriteString(cell)
			if i < len(row)-1 {
				out.WriteString(strings.Repeat(" ", t.widths[i]-utf8.RuneCountInString(cell)+2))
			}
		}
		out.WriteByte('\n')
	}
	t.rows = nil
	_, err := out.WriteTo(t.out)
	return err
}

// below writes a table under the one that the command has written before.
func (c *conn) below(t *table) error {
	if _, err := fmt.Fprintln(c.stdout); err != nil {
		return err
	}
	return t.flush()
}

// fields adds a row for each field of a JSON value. A field of an object within it has the
// names of both, with a dot between them. skip has the fields to leave out.
func (t *table) fields(value []byte, skip ...string) error {
	node, err := parseJSON(value)
	if err != nil {
		return err
	}
	t.field("", node, skip)
	return nil
}

func (t *table) field(name string, value *yaml.Node, skip []string) {
	switch {
	case value.Kind == yaml.MappingNode && len(value.Content) > 0:
		for i := 0; i < len(value.Content); i += 2 {
			if full := strings.TrimPrefix(name+"."+value.Content[i].Value, "."); !slices.Contains(skip, full) {
				t.field(full, value.Content[i+1], skip)
			}
		}
	case slices.ContainsFunc(value.Content, isCollection):
		for i, item := range value.Content {
			t.field(name+"."+strconv.Itoa(i), item, skip)
		}
	default:
		t.add(name, inline(value))
	}
}

// inline returns a value that fits into a cell.
func inline(value *yaml.Node) string {
	switch value.Kind {
	case yaml.MappingNode:
		return "{}"
	case yaml.SequenceNode:
		items := make([]string, len(value.Content))
		for i, item := range value.Content {
			items[i] = item.Value
		}
		return strings.Join(items, ", ")
	default:
		return value.Value
	}
}

func isCollection(n *yaml.Node) bool { return n.Kind != yaml.ScalarNode }

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// printable returns s on one line, and without anything that a terminal takes for a
// command.
func printable(s string) string {
	if strings.IndexFunc(s, unprintable) < 0 {
		return s
	}
	var out strings.Builder
	for _, r := range s {
		if !unprintable(r) {
			out.WriteRune(r)
			continue
		}
		escaped := strconv.QuoteRune(r)
		out.WriteString(escaped[1 : len(escaped)-1])
	}
	return out.String()
}

func unprintable(r rune) bool { return !unicode.IsPrint(r) }

// moment returns a time as the tables show it, and nothing for none.
func moment(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
