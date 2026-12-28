package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// file is what the configuration file holds: the settings of Config, and the
// three that yaml.v3 cannot decode into their type there, json.RawMessage.
// A setting added to Config with a yaml tag is known to the strict decoder
// and to MaskedYAML without another line.
//
// AllowProducerAsWorker is not a setting any more, but a file may still have
// it; see dropProducerAsWorker.
type file struct {
	Config                `yaml:",inline"`
	PersistenceConfig     jsonBlock `yaml:"persistenceConfig"`
	ProducerAuthConfig    jsonBlock `yaml:"producerAuthConfig"`
	WorkerAuthConfig      jsonBlock `yaml:"workerAuthConfig"`
	AllowProducerAsWorker *bool     `yaml:"allowProducerAsWorker,omitempty"`

	// keys has every top-level key of the file. The settings do not tell which
	// ones it has: a number is 0 without its key, and with one that has no value.
	keys map[string]yaml.Node `yaml:"-"`
}

func (f *file) config() *Config {
	c := f.Config
	c.PersistenceConfig = json.RawMessage(f.PersistenceConfig)
	c.ProducerAuthConfig = json.RawMessage(f.ProducerAuthConfig)
	c.WorkerAuthConfig = json.RawMessage(f.WorkerAuthConfig)
	return &c
}

// The YAML tags the loader looks at.
const (
	mergeTag     = "!!merge"
	stringTag    = "!!str"
	timestampTag = "!!timestamp"
	nullTag      = "!!null"
)

// jsonBlock is a setting that the server hands on as JSON, to the storage or
// to an auth provider. The file writes it as a mapping, or as a string that
// holds the JSON, which is what the environment variables take.
type jsonBlock json.RawMessage

// UnmarshalYAML returns its errors as a yaml.TypeError, which lets the
// decoder go on and report the rest of the file too.
func (b *jsonBlock) UnmarshalYAML(node *yaml.Node) error {
	data, err := blockJSON(node)
	var mismatch *yaml.TypeError
	switch {
	case err == nil:
		*b = data
		return nil
	case errors.As(err, &mismatch):
		return mismatch
	default:
		return &yaml.TypeError{Errors: []string{fmt.Sprintf("line %d: %v", node.Line, err)}}
	}
}

func blockJSON(node *yaml.Node) ([]byte, error) {
	switch {
	case node.Kind == yaml.MappingNode:
		textualize(node)
		var block map[string]any
		if err := node.Decode(&block); err != nil {
			return nil, err
		}
		return json.Marshal(block)
	case node.Kind == yaml.ScalarNode && node.ShortTag() == stringTag:
		data := []byte(strings.TrimSpace(node.Value))
		if len(data) == 0 {
			return nil, nil
		}
		return data, checkJSON(data)
	default:
		return nil, errors.New("want a mapping, or a string that holds JSON")
	}
}

// textualize keeps what JSON has no other form for as the text in the file:
// the keys, which JSON wants as strings, and the dates. YAML reads an
// unquoted 2026-01-02 as a time, and a token that looks like one would reach
// its provider as "2026-01-02T00:00:00Z".
func textualize(node *yaml.Node) {
	for i, child := range node.Content {
		isKey := node.Kind == yaml.MappingNode && i%2 == 0 && !isMergeKey(child)
		if child.Kind == yaml.ScalarNode && (isKey || child.ShortTag() == timestampTag) {
			child.Tag = stringTag
		}
		textualize(child)
	}
}

// readFile reads the configuration file at path. It returns nil when the file
// gives nothing to go on with, because it cannot be read or is not YAML;
// otherwise the result holds the settings that could be read, whatever else
// is wrong with the file.
func readFile(path string) (*file, []error) {
	// #nosec G304 -- path is explicitly selected by the operator at startup.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, []error{fmt.Errorf("configuration file: %w", err)}
	}
	return parseFile(path, data)
}

func parseFile(path string, data []byte) (*file, []error) {
	var f file
	errs, usable := decodeStrict(path, data, &f)
	if !usable {
		return nil, errs
	}
	// decodeStrict has reported what this could find wrong with the document.
	_ = yaml.Unmarshal(data, &f.keys)
	return &f, errs
}

// decodeStrict reads the YAML document in data, the content of the file at
// path, into the struct that settings points to, and returns everything in it
// that does not fit there. usable is false when data is not YAML.
func decodeStrict(path string, data []byte, settings any) (errs []error, usable bool) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return []error{fileError(path, err.Error())}, false
	}
	errs = checkKeys(path, &document, reflect.TypeOf(settings).Elem())

	decoder := yaml.NewDecoder(bytes.NewReader(data))
	// checkKeys says where an unknown key belongs, which the decoder does
	// not. Once it has found one the decoder only looks for other mistakes;
	// when it has found none the decoder has the last word.
	decoder.KnownFields(len(errs) == 0)
	err := decoder.Decode(settings)
	var mismatches *yaml.TypeError
	switch {
	case errors.Is(err, io.EOF):
		return nil, true // an empty file, or comments only: nothing is set
	case errors.As(err, &mismatches):
		for _, problem := range mismatches.Errors {
			errs = append(errs, fileError(path, problem))
		}
	case err != nil:
		return append(errs, fileError(path, err.Error())), false
	}
	return append(errs, checkSingle(path, decoder)...), true
}

func fileError(path, problem string) error {
	return &FileError{File: path, Problem: strings.TrimPrefix(problem, "yaml: ")}
}

// checkSingle refuses a second YAML document, which would otherwise be
// ignored as a whole. The separator alone at the end of a file is harmless.
func checkSingle(path string, decoder *yaml.Decoder) []error {
	var next yaml.Node
	err := decoder.Decode(&next)
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err != nil:
		return []error{fileError(path, err.Error())}
	case next.Content[0].ShortTag() == nullTag:
		return nil
	}
	return []error{fileError(path, fmt.Sprintf("line %d: a second YAML document; the configuration is one document", next.Content[0].Line))}
}

// checkKeys returns an error for every key of the document that is not a
// setting of the struct type t: a RemovedKeyError for one that a release
// removed, an UnknownKeyError for any other.
func checkKeys(path string, document *yaml.Node, t reflect.Type) []error {
	if len(document.Content) == 0 {
		return nil
	}
	check := &keyCheck{file: path, seen: make(map[keyVisit]bool), reported: make(map[string]bool)}
	check.mapping(document.Content[0], t, "")
	return check.errs
}

// keyCheck walks the mappings of the configuration file next to the structs
// they are decoded into. It follows aliases and merges ("<<") as the decoder
// does, because a key that arrives through one is as set as one written in
// place.
type keyCheck struct {
	file string
	errs []error
	// reported has the keys already in errs: a key both written in place and
	// merged in is one mistake.
	reported map[string]bool
	// seen ends the walk at an anchor that contains itself. The decoder
	// refuses such a file, but after this walk.
	seen map[keyVisit]bool
}

// keyVisit is a mapping read as the settings below prefix.
type keyVisit struct {
	node   *yaml.Node
	prefix string
}

// mapping checks the keys of node against the settings of the struct type t.
// Anything that is not a mapping, or does not go into a struct, has no keys
// to check: the decoder reports a mapping where a number belongs.
func (k *keyCheck) mapping(node *yaml.Node, t reflect.Type, prefix string) {
	node = resolveAlias(node)
	visit := keyVisit{node: node, prefix: prefix}
	if node.Kind != yaml.MappingNode || t.Kind() != reflect.Struct || k.seen[visit] {
		return
	}
	k.seen[visit] = true
	settings := settingsOf(t)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if isMergeKey(key) {
			k.merge(resolveAlias(value), t, prefix)
			continue
		}
		// The key is read the way the decoder reads it, so an alias is
		// followed and a tagged scalar is converted. The decoder reports a
		// list or a mapping in the place of a key.
		var word string
		if key.Decode(&word) != nil {
			continue
		}
		name := prefix + word
		if setting, known := settings[word]; known {
			k.mapping(value, setting, name+".")
		} else if !k.reported[name] {
			k.reported[name] = true
			k.errs = append(k.errs, unknownKey(k.file, name, key.Line))
		}
	}
}

// isMergeKey reports whether key is the YAML merge key. It is the decoder's
// own test: the scalar "<<" that no tag turns into something else.
func isMergeKey(key *yaml.Node) bool {
	return key.Kind == yaml.ScalarNode && key.Value == "<<" &&
		(key.Tag == "" || key.Tag == "!" || key.ShortTag() == mergeTag)
}

// merge checks the value of a merge key: one mapping, or a list of them.
func (k *keyCheck) merge(value *yaml.Node, t reflect.Type, prefix string) {
	if value.Kind != yaml.SequenceNode {
		k.mapping(value, t, prefix)
		return
	}
	for _, item := range value.Content {
		k.mapping(item, t, prefix)
	}
}

// resolveAlias returns the node that node stands for.
func resolveAlias(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

func unknownKey(path, name string, line int) error {
	if removed, ok := removedYAMLKeys[name]; ok {
		return removed.errorFor(name, false)
	}
	return &UnknownKeyError{Key: name, File: path, Line: line}
}

// settingsOf returns the keys that the struct type t takes in the
// configuration file and the type of each, by the rules of yaml.v3.
func settingsOf(t reflect.Type) map[string]reflect.Type {
	settings := make(map[string]reflect.Type, t.NumField())
	for i := range t.NumField() {
		field := t.Field(i)
		key, option, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		switch {
		case key == "-" || !field.IsExported():
		case option == "inline":
			maps.Copy(settings, settingsOf(field.Type))
		case key == "":
			settings[strings.ToLower(field.Name)] = field.Type
		default:
			settings[key] = field.Type
		}
	}
	return settings
}
