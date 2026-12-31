package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"

	"github.com/gomcpgo/mcp/pkg/protocol"
)

// Tools is a ToolHandler made of tools that are registered one at a time
// with AddTool. Each tool is its definition, a struct type for its arguments
// and the function that runs it, in one call, so the list of tools, their
// schemas and the code that reads the arguments can not drift apart.
//
//	type SearchArgs struct {
//		Query string `json:"query" description:"What to search for"`
//		Limit int    `json:"limit,omitempty" description:"Maximum number of results"`
//		Sort  string `json:"sort,omitempty" enum:"new,top"`
//	}
//
//	tools := handler.NewTools()
//	handler.AddTool(tools, protocol.Tool{Name: "search", Description: "Searches the index"},
//		func(ctx context.Context, args SearchArgs) (*protocol.CallToolResponse, error) {
//			...
//		})
//	registry.RegisterToolHandler(tools)
type Tools struct {
	order []string
	tools map[string]*typedTool
}

type typedTool struct {
	definition protocol.Tool
	schema     map[string]interface{}
	call       func(ctx context.Context, arguments json.RawMessage) (*protocol.CallToolResponse, error)
}

func NewTools() *Tools {
	return &Tools{tools: make(map[string]*typedTool)}
}

// AddTool registers one tool. Args is a struct, and the input schema of the
// tool is derived from its fields:
//
//   - the name of an argument is the name in the json tag
//   - an argument is required unless its json tag has omitempty or the field
//     is a pointer
//   - the description tag is the description of the argument
//   - the enum tag lists the values a string argument can have, with commas
//
// When the tool is called, the arguments are checked against that schema and
// decoded into Args. Arguments that do not fit give an error that names the
// argument, and run is not called.
//
// An integer argument must be between -(2^53 - 1) and 2^53 - 1. JSON does
// not carry a larger one exactly, so it is refused and not rounded. Take a
// larger number as a string.
//
// AddTool panics when Args can not be described (not a struct, an embedded
// field, a type that contains itself, a type with no JSON form, the string
// option of the json tag) or when the name is taken. Those are mistakes in
// the program, and they show at startup.
func AddTool[Args any](t *Tools, tool protocol.Tool, run func(ctx context.Context, args Args) (*protocol.CallToolResponse, error)) {
	argsType := reflect.TypeOf((*Args)(nil)).Elem()
	if argsType.Kind() != reflect.Struct {
		panic(fmt.Sprintf("handler.AddTool %q: the arguments type must be a struct, got %s", tool.Name, argsType))
	}
	if _, taken := t.tools[tool.Name]; taken {
		panic(fmt.Sprintf("handler.AddTool %q: a tool with this name is already registered", tool.Name))
	}

	schema := schemaOf(argsType, nil)
	encoded, err := json.Marshal(schema)
	if err != nil {
		panic(fmt.Sprintf("handler.AddTool %q: %v", tool.Name, err))
	}
	tool.InputSchema = encoded

	t.order = append(t.order, tool.Name)
	t.tools[tool.Name] = &typedTool{
		definition: tool,
		schema:     schema,
		call: func(ctx context.Context, arguments json.RawMessage) (*protocol.CallToolResponse, error) {
			var args Args
			if err := json.Unmarshal(arguments, &args); err != nil {
				return nil, fmt.Errorf("invalid arguments for tool %q: %v", tool.Name, err)
			}
			return run(ctx, args)
		},
	}
}

// ListTools returns the tools in the order they were registered.
func (t *Tools) ListTools(ctx context.Context) (*protocol.ListToolsResponse, error) {
	tools := make([]protocol.Tool, 0, len(t.order))
	for _, name := range t.order {
		tools = append(tools, t.tools[name].definition)
	}
	return &protocol.ListToolsResponse{Tools: tools}, nil
}

// CallTool checks the arguments and runs the tool. Arguments that do not fit
// are a plain error, which the server sends as a tool result with isError
// set so that the model can correct the call. An unknown tool is a protocol
// error, as the specification asks.
func (t *Tools) CallTool(ctx context.Context, req *protocol.CallToolRequest) (*protocol.CallToolResponse, error) {
	tool, ok := t.tools[req.Name]
	if !ok {
		return nil, &protocol.Error{Code: protocol.InvalidParams, Message: "Unknown tool: " + req.Name}
	}

	// The arguments arrive as a map. They go through JSON once more, so that
	// they are checked and decoded in the form a client sends, also when a
	// test calls CallTool with Go values such as an int or a []string.
	raw, err := json.Marshal(req.Arguments)
	if err != nil {
		return nil, fmt.Errorf("invalid arguments for tool %q: %v", req.Name, err)
	}
	arguments := map[string]interface{}{}
	if req.Arguments != nil {
		if err := json.Unmarshal(raw, &arguments); err != nil {
			return nil, fmt.Errorf("invalid arguments for tool %q: %v", req.Name, err)
		}
	}
	if err := checkValue(tool.schema, arguments, ""); err != nil {
		return nil, fmt.Errorf("invalid arguments for tool %q: %v", req.Name, err)
	}
	return tool.call(ctx, raw)
}

// maxExactInteger is 2^53 - 1, the largest integer that a JSON number, read
// as a float64, is sure to carry exactly.
const maxExactInteger = 1<<53 - 1

var (
	rawMessageType  = reflect.TypeOf(json.RawMessage{})
	unmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()
)

// schemaOf is the JSON schema of a Go type, as far as checkValue reads it:
// type, properties, required, items, additionalProperties and enum. A type
// that decodes itself, or can hold anything, gets the empty schema. inside
// lists the structs that t is a part of.
func schemaOf(t reflect.Type, inside []reflect.Type) map[string]interface{} {
	if t == rawMessageType || t.Kind() == reflect.Interface ||
		t.Implements(unmarshalerType) || reflect.PointerTo(t).Implements(unmarshalerType) {
		return map[string]interface{}{}
	}

	switch t.Kind() {
	case reflect.Ptr:
		return schemaOf(t.Elem(), inside)
	case reflect.String:
		return map[string]interface{}{"type": "string"}
	case reflect.Bool:
		return map[string]interface{}{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]interface{}{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]interface{}{"type": "number"}
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			// encoding/json reads a []byte from a base64 string.
			return map[string]interface{}{"type": "string"}
		}
		return map[string]interface{}{"type": "array", "items": schemaOf(t.Elem(), inside)}
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			panic(fmt.Sprintf("handler.AddTool: %s: the keys of a map in tool arguments must be strings", t))
		}
		return map[string]interface{}{"type": "object", "additionalProperties": schemaOf(t.Elem(), inside)}
	case reflect.Struct:
		return structSchema(t, inside)
	}
	panic(fmt.Sprintf("handler.AddTool: the type %s can not be used in tool arguments", t))
}

func structSchema(t reflect.Type, inside []reflect.Type) map[string]interface{} {
	for _, outer := range inside {
		if outer == t {
			panic(fmt.Sprintf("handler.AddTool: %s: a type that contains itself is not supported in tool arguments", t))
		}
	}
	inside = append(inside, t)

	properties := map[string]interface{}{}
	required := []string{}

	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		// Before the check for unexported fields: encoding/json also reads
		// the fields of an embedded struct whose type name is unexported.
		if field.Anonymous {
			panic(fmt.Sprintf("handler.AddTool: %s: embedded fields are not supported in tool arguments", t))
		}
		if !field.IsExported() {
			continue
		}
		jsonTag := strings.Split(field.Tag.Get("json"), ",")
		name, options := jsonTag[0], jsonTag[1:]
		if name == "-" && len(options) == 0 {
			continue
		}
		if name == "" {
			name = field.Name
		}

		property := schemaOf(field.Type, inside)
		if description := field.Tag.Get("description"); description != "" {
			property["description"] = description
		}
		if enum := field.Tag.Get("enum"); enum != "" {
			if property["type"] != "string" {
				panic(fmt.Sprintf("handler.AddTool: %s.%s: the enum tag is for string fields", t, field.Name))
			}
			values := strings.Split(enum, ",")
			for i := range values {
				values[i] = strings.TrimSpace(values[i])
			}
			property["enum"] = values
		}
		properties[name] = property

		optional := field.Type.Kind() == reflect.Ptr
		for _, option := range options {
			if option == "omitempty" {
				optional = true
			}
			if option == "string" {
				// It makes encoding/json read a number from a string, which
				// the schema would have to say too.
				panic(fmt.Sprintf("handler.AddTool: %s.%s: the string option of the json tag is not supported in tool arguments", t, field.Name))
			}
		}
		if !optional {
			required = append(required, name)
		}
	}

	schema := map[string]interface{}{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// checkValue checks a decoded JSON value against a schema made by schemaOf.
// path names the value in the error, and is empty for the arguments as a
// whole.
func checkValue(schema map[string]interface{}, value interface{}, path string) error {
	wrongType := func(want string) error {
		return fmt.Errorf("%s must be %s, got %s", describe(path), want, jsonTypeOf(value))
	}

	switch schema["type"] {
	case "string":
		s, ok := value.(string)
		if !ok {
			return wrongType("a string")
		}
		if enum, ok := schema["enum"].([]string); ok {
			for _, allowed := range enum {
				if s == allowed {
					return nil
				}
			}
			return fmt.Errorf("%s must be one of %s, got %q", describe(path), strings.Join(enum, ", "), s)
		}

	case "boolean":
		if _, ok := value.(bool); !ok {
			return wrongType("a boolean")
		}

	case "number":
		if _, ok := value.(float64); !ok {
			return wrongType("a number")
		}

	case "integer":
		n, ok := value.(float64)
		if !ok || n != math.Trunc(n) {
			return wrongType("an integer")
		}
		// From 2^53 on a float64 no longer holds every integer, so the value
		// may already be a rounded one.
		if math.Abs(n) > maxExactInteger {
			return fmt.Errorf("%s is out of range, an integer argument must be between -%d and %d", describe(path), int64(maxExactInteger), int64(maxExactInteger))
		}

	case "array":
		items, ok := value.([]interface{})
		if !ok {
			return wrongType("an array")
		}
		itemSchema := schema["items"].(map[string]interface{})
		for i, item := range items {
			if err := checkValue(itemSchema, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}

	case "object":
		object, ok := value.(map[string]interface{})
		if !ok {
			return wrongType("an object")
		}
		// Sorted, so that the same wrong call always gives the same error.
		keys := make([]string, 0, len(object))
		for key := range object {
			keys = append(keys, key)
		}
		sort.Strings(keys)

		properties, isStruct := schema["properties"].(map[string]interface{})
		if !isStruct {
			valueSchema := schema["additionalProperties"].(map[string]interface{})
			for _, key := range keys {
				if err := checkValue(valueSchema, object[key], join(path, key)); err != nil {
					return err
				}
			}
			return nil
		}

		required, _ := schema["required"].([]string)
		for _, name := range required {
			if object[name] == nil {
				return fmt.Errorf("%s is required", describe(join(path, name)))
			}
		}
		for _, key := range keys {
			property, known := properties[key]
			if !known {
				names := make([]string, 0, len(properties))
				for name := range properties {
					names = append(names, name)
				}
				sort.Strings(names)
				return fmt.Errorf("unknown %s, the known ones are: %s", describe(join(path, key)), strings.Join(names, ", "))
			}
			// null for an argument that is not required counts as left out.
			if object[key] == nil {
				continue
			}
			if err := checkValue(property.(map[string]interface{}), object[key], join(path, key)); err != nil {
				return err
			}
		}
	}
	return nil
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func describe(path string) string {
	if path == "" {
		return "the arguments"
	}
	return fmt.Sprintf("argument %q", path)
}

func jsonTypeOf(value interface{}) string {
	switch value.(type) {
	case nil:
		return "null"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case float64:
		return "a number"
	case []interface{}:
		return "an array"
	default:
		return "an object"
	}
}
