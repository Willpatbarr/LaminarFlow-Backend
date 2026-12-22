/*
╔═ mcp_schema.go ═══════════════════════════════════════════════════════════════════════
║  input guard · an MCP tool's arguments fit its input schema
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      toolSchema          func    a tool's input schema, from its arguments struct
║      decodeArguments     func    raw arguments in, the struct or a located 422 out
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      addMCPTool    →  before a tool runs
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package api

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/jsonschema-go/jsonschema"
)

// LBE-60. The go-sdk's typed mcp.AddTool checks arguments itself and answers a misfit in its
// own plain text, before any code here runs. The tools are promised to fail with a JSON object
// holding a stable `code`, so the check is made here, against the schema the SDK would infer.

// toolSchema infers In's input schema exactly as mcp.AddTool does. It panics on a type with
// no schema, as mcp.AddTool does: that is a mistake in the code, found when the server starts.
func toolSchema[In any](name string) (*jsonschema.Schema, *jsonschema.Resolved) {
	schema, err := jsonschema.For[In](&jsonschema.ForOptions{})
	if err != nil {
		panic("mcp tool " + name + ": input schema: " + err.Error())
	}

	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	if err != nil {
		panic("mcp tool " + name + ": input schema: " + err.Error())
	}

	return schema, resolved
}

// decodeArguments checks raw against the schema and decodes it into in. No arguments at all
// are the same as an empty object. The error is a 422 with an entry for each misfit, at
// arguments.<name>; no entry repeats a value.
func decodeArguments(raw json.RawMessage, schema *jsonschema.Resolved, in any) *Error {
	args := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return argumentsError(&huma.ErrorDetail{Location: "arguments", Message: "expected object"})
		}
	}

	// The validator decides; it stops at the first misfit and quotes the value, so what is
	// wrong is worked out separately.
	if err := schema.Validate(args); err != nil {
		details := schemaMisfits(args, schema.Schema(), "arguments")
		if len(details) == 0 {
			details = []*huma.ErrorDetail{{Location: "arguments", Message: "does not match the schema"}}
		}

		return argumentsError(details...)
	}

	// Decoded from the checked value, not from raw: 2.0 is an integer to the schema, and
	// encoding/json takes it as one only once it is written 2.
	b, err := json.Marshal(args)
	if err == nil {
		err = json.Unmarshal(b, in)
	}
	if err != nil {
		// What fits the schema and not the struct is an integer too large for an int.
		at := "arguments"
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			at += "." + te.Field
		}

		return argumentsError(&huma.ErrorDetail{Location: at, Message: "out of range"})
	}

	return nil
}

func argumentsError(details ...*huma.ErrorDetail) *Error {
	e := NewError(http.StatusUnprocessableEntity, defaultCode(http.StatusUnprocessableEntity),
		"the arguments did not match the tool's schema")
	e.Errors = details

	return e
}

// schemaMisfits lists what is wrong with v, sorted by location. It knows the keywords the
// inferred schemas use: type, required, properties, additionalProperties and items.
func schemaMisfits(v any, s *jsonschema.Schema, at string) []*huma.ErrorDetail {
	types := s.Types
	if s.Type != "" {
		types = []string{s.Type}
	}
	if len(types) > 0 && !slices.ContainsFunc(types, func(t string) bool { return isJSONType(v, t) }) {
		// An optional value is ["null", <type>]; the type is the useful half.
		return []*huma.ErrorDetail{{Location: at, Message: "expected " + types[len(types)-1]}}
	}

	var out []*huma.ErrorDetail
	switch x := v.(type) {
	case []any:
		if s.Items != nil {
			for i, e := range x {
				out = append(out, schemaMisfits(e, s.Items, at+"["+strconv.Itoa(i)+"]")...)
			}
		}
	case map[string]any:
		for _, name := range s.Required {
			if _, ok := x[name]; !ok {
				out = append(out, &huma.ErrorDetail{Location: at + "." + name, Message: "required"})
			}
		}
		for name, e := range x {
			switch p, ok := s.Properties[name]; {
			case ok:
				out = append(out, schemaMisfits(e, p, at+"."+name)...)
			case s.AdditionalProperties == nil:
			case s.AdditionalProperties.Not != nil: // how the library writes false
				out = append(out, &huma.ErrorDetail{Location: at + "." + name, Message: "unexpected argument"})
			default:
				out = append(out, schemaMisfits(e, s.AdditionalProperties, at+"."+name)...)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Location < out[j].Location })
	}

	return out
}

func isJSONType(v any, want string) bool {
	switch x := v.(type) {
	case nil:
		return want == "null"
	case bool:
		return want == "boolean"
	case string:
		return want == "string"
	case float64:
		return want == "number" || want == "integer" && x == math.Trunc(x)
	case []any:
		return want == "array"
	case map[string]any:
		return want == "object"
	}

	return false
}
