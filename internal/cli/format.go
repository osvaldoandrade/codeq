package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// format is how a command prints what the server has answered. It is a flag.
type format string

const (
	formatJSON  format = "json"
	formatYAML  format = "yaml"
	formatTable format = "table"

	flagOutput = "output"
)

func (f format) String() string { return string(f) }

// Type names the values in the help.
func (format) Type() string { return "format" }

// Set takes the value of the flag.
func (f *format) Set(value string) error {
	if !slices.Contains([]format{formatJSON, formatYAML, formatTable}, format(value)) {
		return errors.New("use json, yaml or table")
	}
	*f = format(value)
	return nil
}

// prints returns cmd, which prints an answer of the server, with the flag --output. def is
// the format without the flag, and empty when that is a line about what was done.
func prints(cmd *cobra.Command, def format) *cobra.Command {
	usage := "json, which is the answer of the server as it is, yaml or table"
	if def == "" {
		usage += " (default one line)"
	}
	return addOutput(cmd, def, usage)
}

// printsOwn is prints for a command with something else to print than an answer of the
// server. usual is what it prints without the flag.
func printsOwn(cmd *cobra.Command, usual string) *cobra.Command {
	return addOutput(cmd, "", "json, yaml or table (default "+usual+")")
}

func addOutput(cmd *cobra.Command, f format, usage string) *cobra.Command {
	cmd.Flags().VarP(&f, flagOutput, "o", usage)
	_ = cmd.RegisterFlagCompletionFunc(flagOutput, cobra.FixedCompletions([]cobra.Completion{"json", "yaml", "table"}, cobra.ShellCompDirectiveNoFileComp))
	return cmd
}

// formatOf returns the format of a command. One without a choice has an empty one.
func formatOf(cmd *cobra.Command) format {
	if flag := cmd.Flags().Lookup(flagOutput); flag != nil {
		if f, ok := flag.Value.(*format); ok {
			return *f
		}
	}
	return ""
}

// forPrograms reports whether the output is JSON or YAML.
func (f format) forPrograms() bool { return f == formatJSON || f == formatYAML }

// write writes a JSON value as it is, or the YAML that says the same.
func (f format) write(out io.Writer, value []byte) error {
	text := append(slices.Clip(value), '\n')
	if f == formatYAML {
		var err error
		if text, err = asYAML(value); err != nil {
			return err
		}
	}
	_, err := out.Write(text)
	return err
}

// printOwn writes something that is not an answer of the server.
func (f format) printOwn(out io.Writer, v any) error {
	value, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if f.forPrograms() {
		return f.write(out, value)
	}
	t := newTable(out, "FIELD", "VALUE")
	return errors.Join(t.fields(value), t.flush())
}

// print writes the last answer of the server, for a program or with text for a person.
func (c *conn) print(text func() error) error {
	c.settled()
	if c.format.forPrograms() {
		return c.format.write(c.stdout, c.answer())
	}
	return text()
}

// printFields writes the last answer of the server, for a person as a table of its fields.
// skip has the ones to leave out, and more writes what comes below the table.
func (c *conn) printFields(more func() error, skip ...string) error {
	return c.print(func() error {
		t := newTable(c.stdout, "FIELD", "VALUE")
		if err := t.fields(c.answer(), skip...); err != nil {
			return err
		}
		if err := t.flush(); err != nil || more == nil {
			return err
		}
		return more()
	})
}

// done says that a change is made. With --output it prints the answer to it.
func (c *conn) done(format string, args ...any) error {
	if c.format != "" {
		return c.printFields(nil)
	}
	return c.say(format, args...)
}

// tell is done for a line that has its own words since before there was a format.
func (c *conn) tell(format string, args ...any) error {
	if c.format != "" {
		return c.printFields(nil)
	}
	c.settled()
	_, err := fmt.Fprintf(c.stdout, format+"\n", args...)
	return err
}

// say writes a line about something that went well.
func (c *conn) say(format string, args ...any) error {
	c.settled()
	_, err := fmt.Fprintln(c.stdout, c.ok("[OK]"), printable(fmt.Sprintf(format, args...)))
	return err
}

// Tags of YAML.
const (
	tagText = "!!str"
	tagNull = "!!null"
)

// asYAML returns a JSON value as YAML. The fields keep their order, and the numbers their
// digits.
func asYAML(value []byte) ([]byte, error) {
	node, err := parseJSON(value)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := errors.Join(encoder.Encode(node), encoder.Close()); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// parseJSON returns a JSON value as the nodes of YAML, which have an order.
func parseJSON(value []byte) (*yaml.Node, error) {
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	return nextNode(decoder)
}

// nextNode returns the next value of decoder.
func nextNode(decoder *json.Decoder) (*yaml.Node, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch v := token.(type) {
	case json.Delim:
		return nextCollection(decoder, v)
	case string:
		return textNode(v), nil
	case json.Number:
		return &yaml.Node{Kind: yaml.ScalarNode, Value: v.String()}, nil
	case bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(v)}, nil
	default:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: tagNull, Value: "null"}, nil
	}
}

// nextCollection returns the rest of the object or the array that opened begins.
func nextCollection(decoder *json.Decoder, opened json.Delim) (*yaml.Node, error) {
	node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if opened == '[' {
		node.Kind, node.Tag = yaml.SequenceNode, "!!seq"
	}
	// The decoder returns the names of an object like its values, one after the other.
	for decoder.More() {
		next, err := nextNode(decoder)
		if err != nil {
			return nil, err
		}
		node.Content = append(node.Content, next)
	}
	if len(node.Content) == 0 {
		node.Style = yaml.FlowStyle // {} and [] are the only ways to write them
	}
	_, err := decoder.Token() // the end of it
	return node, err
}

// notText matches the text that some parsers of YAML read as something else: version 1.1
// has more words for true and false, and numbers with colons.
var notText = regexp.MustCompile(`(?i)^(y|n|yes|no|on|off)$|^[-+]?[0-9][0-9_]*(:[0-5]?[0-9])+(\.[0-9_]*)?$`)

func textNode(s string) *yaml.Node {
	node := &yaml.Node{Kind: yaml.ScalarNode, Tag: tagText, Value: s}
	if notText.MatchString(s) {
		node.Style = yaml.DoubleQuotedStyle
	}
	return node
}
