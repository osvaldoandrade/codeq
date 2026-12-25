package openapi

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// CheckValue returns what is wrong with a JSON value, or nil when it fits the
// schema and has no field that the schema does not mention.
func CheckValue(schema *jsonschema.Schema, value any) error {
	return errors.Join(invalid(schema.Validate(value)), unmentioned(unmentionedFields([]*jsonschema.Schema{schema}, value, "")))
}

// CheckTypes fails the test for a schema that has other fields than the Go type it
// describes, or that requires others. The types come with the names of their
// schemas: "Topic" stands for the one in the components, and "Topic.policy" for
// the one of its field. For a field that is a list, it is the one of an entry.
func (d *Document) CheckTypes(tb testing.TB, types map[string]any) {
	tb.Helper()
	for name, value := range types {
		component, field, inside := strings.Cut(name, ".")
		schema := d.Schemas[component]
		if schema != nil && inside {
			schema = schema.Properties[field]
			if schema != nil && schema.Items2020 != nil {
				schema = schema.Items2020
			}
		}
		if schema == nil {
			tb.Errorf("the document has no schema %s for %T", name, value)
			continue
		}
		if got, want := fieldsOf(schema), fieldsOfType(reflect.TypeOf(value)); !maps.Equal(got, want) {
			tb.Errorf("the schema %s has the fields (true for a required one)\n  %v\n%T has\n  %v", name, got, value, want)
		}
	}
}

// fieldsOf returns the fields that a schema mentions for an object, and whether
// it requires each of them in any case.
func fieldsOf(schema *jsonschema.Schema) map[string]bool {
	fields := map[string]bool{}
	for _, part := range partsOf([]*jsonschema.Schema{schema}) {
		for name := range part.Properties {
			fields[name] = false
		}
	}
	for rest := []*jsonschema.Schema{schema}; len(rest) > 0; rest = rest[1:] {
		for _, name := range rest[0].Required {
			fields[name] = true
		}
		rest = append(rest, rest[0].AllOf...)
		if rest[0].Ref != nil {
			rest = append(rest, rest[0].Ref)
		}
	}
	return fields
}

// fieldsOfType returns the fields that a struct has as JSON, and whether each is
// always there. The type of a request can say so with the tag `binding`. In any
// other, a field is there unless its empty value is left out or it belongs to an
// embedded pointer.
func fieldsOfType(t reflect.Type) map[string]bool {
	fields, always := reflect.VisibleFields(t), map[string]bool{}
	binds := slices.ContainsFunc(fields, func(field reflect.StructField) bool { return field.Tag.Get("binding") != "" })
	for _, field := range fields {
		key, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if key == "" || key == "-" {
			continue
		}
		if binds {
			always[key] = strings.Contains(field.Tag.Get("binding"), "required")
			continue
		}
		inPointer := len(field.Index) > 1 && t.Field(field.Index[0]).Type.Kind() == reflect.Pointer
		always[key] = !inPointer && !strings.Contains(options, "omit") // omitempty or omitzero
	}
	return always
}

// Values returns the texts that a field can have by all the enums for it.
func Values(schema *jsonschema.Schema, field string) []string {
	var values []string
	schemas, _ := schemasOf(partsOf([]*jsonschema.Schema{schema}), field)
	for _, part := range partsOf(schemas) {
		if part.Enum == nil {
			continue
		}
		if values == nil {
			for _, value := range part.Enum.Values {
				values = append(values, fmt.Sprint(value))
			}
		}
		values = slices.DeleteFunc(values, func(value string) bool { return !slices.Contains(part.Enum.Values, any(value)) })
	}
	return values
}

// invalid gives an error of the validator the places in the document.
func invalid(err error) error {
	var invalid *jsonschema.ValidationError
	if errors.As(err, &invalid) {
		return errors.New(strings.ReplaceAll(invalid.GoString(), location, ""))
	}
	return err
}

func unmentioned(names []string) error {
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("the document does not mention %s", strings.Join(names, ", "))
}

// unmentionedFields returns the places in value of the fields that none of the
// schemas mentions. All of the schemas apply to value. When none of them
// mentions any field, value is free to have what it wants.
func unmentionedFields(schemas []*jsonschema.Schema, value any, at string) []string {
	var found []string
	parts := partsOf(schemas)
	switch value := value.(type) {
	case []any:
		items := make([]*jsonschema.Schema, 0, len(parts))
		for _, part := range parts {
			items = append(items, part.Items2020)
		}
		for i, item := range value {
			found = append(found, unmentionedFields(items, item, at+"/"+strconv.Itoa(i))...)
		}
	case map[string]any:
		for _, name := range slices.Sorted(maps.Keys(value)) {
			applying, mentioned := schemasOf(parts, name)
			if !mentioned {
				found = append(found, at+"/"+name)
				continue
			}
			found = append(found, unmentionedFields(applying, value[name], at+"/"+name)...)
		}
	}
	return found
}

// partsOf returns the schemas and all others that apply to the same value because
// of them: what they refer to, and what they combine.
func partsOf(schemas []*jsonschema.Schema) []*jsonschema.Schema {
	var parts []*jsonschema.Schema
	for rest := schemas; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]
		if part == nil || slices.Contains(parts, part) {
			continue
		}
		parts = append(parts, part)
		rest = slices.Concat(rest, []*jsonschema.Schema{part.Ref, part.If, part.Then, part.Else}, part.AllOf, part.AnyOf, part.OneOf)
	}
	return parts
}

// schemasOf returns the schemas that parts have for a field, and whether they
// mention it.
func schemasOf(parts []*jsonschema.Schema, field string) (schemas []*jsonschema.Schema, mentioned bool) {
	free := true
	for _, part := range parts {
		free = free && part.Properties == nil && part.PatternProperties == nil && part.AdditionalProperties == nil
		if named := namedSchemas(part, field); len(named) > 0 {
			schemas, mentioned = append(schemas, named...), true
			continue
		}
		switch others := part.AdditionalProperties.(type) {
		case *jsonschema.Schema:
			schemas, mentioned = append(schemas, others), true
		case bool:
			mentioned = mentioned || others
		}
	}
	return schemas, mentioned || free
}

// namedSchemas returns the schemas that one schema has for the name of a field.
func namedSchemas(schema *jsonschema.Schema, field string) []*jsonschema.Schema {
	var named []*jsonschema.Schema
	if property, ok := schema.Properties[field]; ok {
		named = append(named, property)
	}
	for pattern, property := range schema.PatternProperties {
		if pattern.MatchString(field) {
			named = append(named, property)
		}
	}
	return named
}
