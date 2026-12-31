package handler

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/gomcpgo/mcp/pkg/protocol"
)

type searchFilter struct {
	Author string `json:"author" description:"Only posts of this author"`
	MinAge *int   `json:"min_age"`
}

type searchArgs struct {
	Query   string            `json:"query" description:"What to search for"`
	Limit   int               `json:"limit,omitempty" description:"Maximum number of results"`
	Sort    string            `json:"sort,omitempty" enum:"new, top"`
	Tags    []string          `json:"tags,omitempty"`
	Exact   bool              `json:"exact,omitempty"`
	Score   float64           `json:"score,omitempty"`
	Filter  *searchFilter     `json:"filter"`
	Labels  map[string]string `json:"labels,omitempty"`
	Extra   interface{}       `json:"extra,omitempty"`
	Skipped string            `json:"-"`
	private string
}

// newSearchTools registers one tool that records the arguments it got.
func newSearchTools(got *searchArgs) *Tools {
	tools := NewTools()
	AddTool(tools, protocol.Tool{Name: "search", Description: "Searches the index"},
		func(ctx context.Context, args searchArgs) (*protocol.CallToolResponse, error) {
			*got = args
			return &protocol.CallToolResponse{Content: []protocol.ToolContent{{Type: "text", Text: "found"}}}, nil
		})
	return tools
}

func TestAddToolDerivesTheSchema(t *testing.T) {
	tools := newSearchTools(&searchArgs{})
	AddTool(tools, protocol.Tool{Name: "now"},
		func(ctx context.Context, args struct{}) (*protocol.CallToolResponse, error) { return nil, nil })

	list, err := tools.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 2 || list.Tools[0].Name != "search" || list.Tools[1].Name != "now" {
		t.Fatalf("tools = %+v, want search then now", list.Tools)
	}
	if list.Tools[0].Description != "Searches the index" {
		t.Errorf("description = %q", list.Tools[0].Description)
	}

	want := `{
		"type": "object",
		"properties": {
			"query":  {"type": "string", "description": "What to search for"},
			"limit":  {"type": "integer", "description": "Maximum number of results"},
			"sort":   {"type": "string", "enum": ["new", "top"]},
			"tags":   {"type": "array", "items": {"type": "string"}},
			"exact":  {"type": "boolean"},
			"score":  {"type": "number"},
			"filter": {
				"type": "object",
				"properties": {
					"author":  {"type": "string", "description": "Only posts of this author"},
					"min_age": {"type": "integer"}
				},
				"required": ["author"]
			},
			"labels": {"type": "object", "additionalProperties": {"type": "string"}},
			"extra":  {}
		},
		"required": ["query"]
	}`
	assertSameJSON(t, list.Tools[0].InputSchema, want)
	assertSameJSON(t, list.Tools[1].InputSchema, `{"type": "object", "properties": {}}`)
}

func assertSameJSON(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	var gotValue, wantValue interface{}
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatalf("got is not JSON: %s", got)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("want is not JSON: %s", want)
	}
	gotText, _ := json.Marshal(gotValue)
	wantText, _ := json.Marshal(wantValue)
	if string(gotText) != string(wantText) {
		t.Errorf("schema =\n%s\nwant\n%s", gotText, wantText)
	}
}

func TestCallToolDecodesTheArguments(t *testing.T) {
	var got searchArgs
	tools := newSearchTools(&got)

	// The arguments as a client sends them, read from JSON.
	var arguments map[string]interface{}
	json.Unmarshal([]byte(`{
		"query": "go", "limit": 5, "sort": "top", "tags": ["a", "b"], "exact": true, "score": 0.5,
		"filter": {"author": "ann", "min_age": 3}, "labels": {"k": "v"}, "extra": [1, "x"]
	}`), &arguments)

	result, err := tools.CallTool(context.Background(), &protocol.CallToolRequest{Name: "search", Arguments: arguments})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result.Content[0].Text != "found" {
		t.Errorf("result = %+v", result)
	}
	if got.Query != "go" || got.Limit != 5 || got.Sort != "top" || len(got.Tags) != 2 || !got.Exact || got.Score != 0.5 {
		t.Errorf("args = %+v", got)
	}
	if got.Filter == nil || got.Filter.Author != "ann" || got.Filter.MinAge == nil || *got.Filter.MinAge != 3 {
		t.Errorf("filter = %+v", got.Filter)
	}
	if got.Labels["k"] != "v" || got.Extra == nil {
		t.Errorf("labels = %v, extra = %v", got.Labels, got.Extra)
	}
}

func TestCallToolTakesGoValuesAndLeavesOptionalOnesOut(t *testing.T) {
	var got searchArgs
	tools := newSearchTools(&got)

	// The way a test calls a handler: Go values, not what JSON decodes to.
	// null for an argument that is not required counts as left out.
	_, err := tools.CallTool(context.Background(), &protocol.CallToolRequest{Name: "search", Arguments: map[string]interface{}{
		"query": "go",
		"limit": 5,
		"tags":  []string{"a"},
		"sort":  nil,
	}})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if got.Query != "go" || got.Limit != 5 || len(got.Tags) != 1 || got.Sort != "" || got.Filter != nil {
		t.Errorf("args = %+v", got)
	}
}

func TestCallToolRefusesArgumentsThatDoNotFit(t *testing.T) {
	tests := []struct {
		name      string
		arguments string
		wantError string
	}{
		{"no arguments at all", `null`, `argument "query" is required`},
		{"required one missing", `{"limit": 5}`, `argument "query" is required`},
		{"required one is null", `{"query": null}`, `argument "query" is required`},
		{"wrong type", `{"query": "go", "limit": "five"}`, `argument "limit" must be an integer, got a string`},
		{"number with a fraction for an integer", `{"query": "go", "limit": 1.5}`, `argument "limit" must be an integer, got a number`},
		{"not in the enum", `{"query": "go", "sort": "best"}`, `argument "sort" must be one of new, top, got "best"`},
		{"unknown argument", `{"query": "go", "limt": 5}`, `unknown argument "limt", the known ones are: exact, extra, filter, labels, limit, query, score, sort, tags`},
		{"wrong type inside an array", `{"query": "go", "tags": ["a", 7]}`, `argument "tags[1]" must be a string, got a number`},
		{"required one missing in a nested object", `{"query": "go", "filter": {}}`, `argument "filter.author" is required`},
		{"integer that JSON does not carry exactly", `{"query": "go", "limit": 9007199254740993}`, `argument "limit" is out of range, an integer argument must be between -9007199254740991 and 9007199254740991`},
		{"wrong type in a map", `{"query": "go", "labels": {"k": 1}}`, `argument "labels.k" must be a string, got a number`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := searchArgs{Query: "not called"}
			tools := newSearchTools(&called)
			var arguments map[string]interface{}
			if err := json.Unmarshal([]byte(tt.arguments), &arguments); err != nil {
				t.Fatal(err)
			}

			_, err := tools.CallTool(context.Background(), &protocol.CallToolRequest{Name: "search", Arguments: arguments})
			want := `invalid arguments for tool "search": ` + tt.wantError
			if err == nil || err.Error() != want {
				t.Errorf("error = %v\nwant    %s", err, want)
			}
			var rpcErr *protocol.Error
			if errors.As(err, &rpcErr) {
				t.Errorf("arguments that do not fit must be a plain error, so the server sends them as a tool result")
			}
			if called.Query != "not called" {
				t.Errorf("the tool was run with arguments that do not fit")
			}
		})
	}
}

func TestCallToolUnknownToolIsAProtocolError(t *testing.T) {
	tools := newSearchTools(&searchArgs{})

	_, err := tools.CallTool(context.Background(), &protocol.CallToolRequest{Name: "nope"})
	var rpcErr *protocol.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.InvalidParams || rpcErr.Message != "Unknown tool: nope" {
		t.Errorf("error = %v, want a protocol error with code %d", err, protocol.InvalidParams)
	}
}

func TestAddToolPanicsOnMistakesOfTheProgram(t *testing.T) {
	type embedded struct{ searchFilter }
	type badEnum struct {
		Count int `json:"count" enum:"1,2"`
	}
	type badType struct {
		Done chan bool `json:"done"`
	}
	type node struct {
		Kids []node `json:"kids"`
	}
	type stringOption struct {
		Count int `json:"count,string"`
	}
	run := func(want string, add func(tools *Tools)) {
		t.Helper()
		defer func() {
			t.Helper()
			if r := recover(); r == nil || !strings.Contains(r.(string), want) {
				t.Errorf("panic = %v, want one that contains %q", r, want)
			}
		}()
		add(newSearchTools(&searchArgs{}))
	}

	run("already registered", func(tools *Tools) {
		AddTool(tools, protocol.Tool{Name: "search"}, func(context.Context, struct{}) (*protocol.CallToolResponse, error) { return nil, nil })
	})
	run("must be a struct", func(tools *Tools) {
		AddTool(tools, protocol.Tool{Name: "a"}, func(context.Context, string) (*protocol.CallToolResponse, error) { return nil, nil })
	})
	run("embedded fields", func(tools *Tools) {
		AddTool(tools, protocol.Tool{Name: "b"}, func(context.Context, embedded) (*protocol.CallToolResponse, error) { return nil, nil })
	})
	run("enum tag is for string fields", func(tools *Tools) {
		AddTool(tools, protocol.Tool{Name: "c"}, func(context.Context, badEnum) (*protocol.CallToolResponse, error) { return nil, nil })
	})
	run("can not be used in tool arguments", func(tools *Tools) {
		AddTool(tools, protocol.Tool{Name: "d"}, func(context.Context, badType) (*protocol.CallToolResponse, error) { return nil, nil })
	})
	run("contains itself", func(tools *Tools) {
		AddTool(tools, protocol.Tool{Name: "e"}, func(context.Context, node) (*protocol.CallToolResponse, error) { return nil, nil })
	})
	run("string option of the json tag", func(tools *Tools) {
		AddTool(tools, protocol.Tool{Name: "f"}, func(context.Context, stringOption) (*protocol.CallToolResponse, error) { return nil, nil })
	})
}
