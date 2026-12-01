package planner

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/muniperez/munibot/internal/domain"
)

// MaxPlanBytes bounds the planner's final answer.
const MaxPlanBytes = 128 * 1024

// maxJSONDepth bounds nesting; the schema needs at most four levels.
const maxJSONDepth = 16

//go:embed plan.schema.json
var planSchemaJSON []byte

// SchemaJSON returns the v1 plan wire contract (JSON Schema Draft 2020-12),
// as shown to the planner.
func SchemaJSON() []byte { return bytes.Clone(planSchemaJSON) }

var planSchema = mustCompileSchema()

func mustCompileSchema() *jsonschema.Schema {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(planSchemaJSON))
	if err != nil {
		panic(fmt.Sprintf("planner: embedded schema is invalid JSON: %v", err))
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource("plan.schema.json", doc); err != nil {
		panic(fmt.Sprintf("planner: embedded schema: %v", err))
	}
	s, err := c.Compile("plan.schema.json")
	if err != nil {
		panic(fmt.Sprintf("planner: embedded schema does not compile: %v", err))
	}
	return s
}

// Parse strictly decodes a planner answer: exactly one UTF-8 JSON object of at
// most MaxPlanBytes, surrounded only by whitespace, with no duplicate keys and
// conforming to the v1 schema. Errors are a *ValidationError whose issues name
// locations and rules but never echo the untrusted values.
func Parse(output []byte) (domain.PlanDocument, error) {
	var doc domain.PlanDocument
	fail := func(path, code, msg string) error {
		return &ValidationError{Issues: []Issue{{Path: path, Code: code, Message: msg}}}
	}
	if len(output) > MaxPlanBytes {
		return doc, fail("", "too_large", fmt.Sprintf("output exceeds %d bytes", MaxPlanBytes))
	}
	if !utf8.Valid(output) {
		return doc, fail("", "invalid_utf8", "output is not valid UTF-8")
	}
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return doc, fail("", "not_object", "output must be exactly one JSON object with no prose or code fences")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	instance, err := readValue(dec, "", 0)
	if err != nil {
		var ve *ValidationError
		if errors.As(err, &ve) {
			return doc, ve
		}
		return doc, fail("", "malformed_json", "output is not well-formed JSON")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return doc, fail("", "trailing_data", "output has data after the JSON object")
	}
	if err := planSchema.Validate(instance); err != nil {
		var ve *jsonschema.ValidationError
		if !errors.As(err, &ve) {
			return doc, fail("", "schema", "output does not match the plan schema")
		}
		return doc, &ValidationError{Issues: schemaIssues(ve)}
	}
	d := json.NewDecoder(bytes.NewReader(trimmed))
	d.DisallowUnknownFields()
	if err := d.Decode(&doc); err != nil {
		return domain.PlanDocument{}, fail("", "schema", "output does not decode into the plan contract")
	}
	return doc, nil
}

// readValue decodes one JSON value into the generic form the schema validator
// expects, rejecting duplicate object keys.
func readValue(dec *json.Decoder, path string, depth int) (any, error) {
	if depth > maxJSONDepth {
		return nil, &ValidationError{Issues: []Issue{{Path: path, Code: "too_deep", Message: "JSON nesting is too deep"}}}
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := make(map[string]any)
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := kt.(string)
				if !ok {
					return nil, errors.New("object key is not a string")
				}
				child := path + "/" + safeSegment(key)
				if _, dup := obj[key]; dup {
					return nil, &ValidationError{Issues: []Issue{{Path: path, Code: "duplicate_key", Message: "object has a duplicate key"}}}
				}
				v, err := readValue(dec, child, depth+1)
				if err != nil {
					return nil, err
				}
				obj[key] = v
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return obj, nil
		case '[':
			arr := []any{}
			for i := 0; dec.More(); i++ {
				v, err := readValue(dec, fmt.Sprintf("%s/%d", path, i), depth+1)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return arr, nil
		}
		return nil, errors.New("unexpected delimiter")
	default:
		return t, nil
	}
}

// schemaIssues flattens validator errors into value-free issues. Instance
// locations under objects with additionalProperties:false can name an
// unknown key; such keys are untrusted, so only known schema keys are kept.
func schemaIssues(ve *jsonschema.ValidationError) []Issue {
	var issues []Issue
	var walk func(*jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			rule := "schema"
			if e.ErrorKind != nil {
				if kp := e.ErrorKind.KeywordPath(); len(kp) > 0 {
					rule = kp[len(kp)-1]
				}
			}
			issues = append(issues, Issue{Path: safePointer(e.InstanceLocation), Code: "schema", Message: "violates schema rule " + rule})
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)
	if len(issues) > maxIssues {
		issues = issues[:maxIssues]
	}
	return issues
}

var schemaKeys = map[string]bool{
	"schema_version": true, "summary": true, "acceptance": true, "subtasks": true,
	"id": true, "title": true, "instructions": true, "owned_paths": true, "depends_on": true,
	"suggested_provider": true, "suggested_role": true,
}

func safePointer(loc []string) string {
	var b strings.Builder
	for _, part := range loc {
		b.WriteByte('/')
		b.WriteString(safeSegment(part))
	}
	return b.String()
}

// safeSegment keeps schema keys and array indexes and masks anything else.
func safeSegment(part string) string {
	if schemaKeys[part] || isIndex(part) {
		return part
	}
	return "<key>"
}

func isIndex(s string) bool {
	if s == "" || len(s) > 4 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
