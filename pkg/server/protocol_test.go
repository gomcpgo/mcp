package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gomcpgo/mcp/pkg/handler"
	"github.com/gomcpgo/mcp/pkg/mcptest"
	"github.com/gomcpgo/mcp/pkg/protocol"
	"github.com/gomcpgo/mcp/pkg/server"
	"github.com/gomcpgo/mcp/pkg/transport"
)

// These tests talk to a whole server over the protocol, the way a client
// does.

type testTools struct{}

func (testTools) ListTools(ctx context.Context) (*protocol.ListToolsResponse, error) {
	return &protocol.ListToolsResponse{Tools: []protocol.Tool{{
		Name:        "echo",
		Description: "Returns its text",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}}}, nil
}

func (testTools) CallTool(ctx context.Context, req *protocol.CallToolRequest) (*protocol.CallToolResponse, error) {
	text := func(s string) (*protocol.CallToolResponse, error) {
		return &protocol.CallToolResponse{Content: []protocol.ToolContent{{Type: "text", Text: s}}}, nil
	}
	switch req.Name {
	case "echo":
		s, _ := req.Arguments["text"].(string)
		return text(s)
	case "empty":
		return text("")
	case "tenant":
		tenant, _ := ctx.Value(tenantKey{}).(string)
		return text(tenant)
	case "whoami":
		client := handler.ClientInfoFromContext(ctx)
		return text(client.Name + " " + client.Version)
	case "fail":
		return nil, errors.New("upstream said no")
	case "panic":
		var m map[string]int
		m["x"] = 1
		return text("not reached")
	case "nil":
		return nil, nil
	case "nothing":
		return &protocol.CallToolResponse{}, nil
	case "slow":
		time.Sleep(200 * time.Millisecond)
		return text("slow done")
	case "wait":
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
			return text("was not cancelled")
		}
	case "deaf":
		// Ignores the cancel of its context.
		time.Sleep(5 * time.Second)
		return text("deaf done")
	case "ask":
		if _, err := handler.ElicitorFromContext(ctx).Elicit(ctx, "Go on?", json.RawMessage(`{"type":"object"}`)); err != nil {
			return nil, err
		}
		return text("was answered")
	}
	return nil, &protocol.Error{Code: protocol.InvalidParams, Message: "Unknown tool: " + req.Name}
}

func toolOptions() server.Options {
	registry := handler.NewHandlerRegistry()
	registry.RegisterToolHandler(testTools{})
	return server.Options{Name: "test-server", Version: "1.0.0", Registry: registry}
}

// rpcCode returns the JSON-RPC code of err, or 0 when err is not an error
// answer of the server.
func rpcCode(err error) int {
	var rpcErr *protocol.Error
	if errors.As(err, &rpcErr) {
		return rpcErr.Code
	}
	return 0
}

func TestClientHandshakeListAndCall(t *testing.T) {
	client := mcptest.NewClient(t, toolOptions())

	init, err := client.Initialize()
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if init.ServerInfo.Name != "test-server" || init.ProtocolVersion != protocol.Version {
		t.Errorf("initialize answer = %+v", init)
	}

	tools, err := client.ListTools()
	if err != nil || len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("ListTools = %+v, %v", tools, err)
	}

	result, err := client.CallTool("echo", map[string]interface{}{"text": "hello"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result.IsError || len(result.Content) != 1 || result.Content[0].Text != "hello" {
		t.Errorf("result = %+v", result)
	}
}

func TestHandlerLearnsWhoCalls(t *testing.T) {
	client := mcptest.NewClient(t, toolOptions())

	// Before initialize the client is not known.
	result, err := client.CallTool("whoami", nil)
	if err != nil || result.Content[0].Text != " " {
		t.Errorf("before initialize: %+v, %v", result, err)
	}

	if _, err := client.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	result, err = client.CallTool("whoami", nil)
	if err != nil || result.Content[0].Text != "mcptest 1.0.0" {
		t.Errorf("after initialize: %+v, %v", result, err)
	}
}

func TestInstructionsAreSentOnInitialize(t *testing.T) {
	options := toolOptions()
	options.Instructions = "Read the guide first."
	init, err := mcptest.NewClient(t, options).Initialize()
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if init.Instructions != "Read the guide first." {
		t.Errorf("Instructions = %q", init.Instructions)
	}

	// Without the option the field is left out.
	raw, err := mcptest.NewClient(t, toolOptions()).Call(protocol.MethodInitialize, map[string]interface{}{})
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if strings.Contains(string(raw), "instructions") {
		t.Errorf("initialize answer has instructions though none were set: %s", raw)
	}
}

func TestToolsListChangedIsDeclaredWhenAskedFor(t *testing.T) {
	init, err := mcptest.NewClient(t, toolOptions()).Initialize()
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if init.Capabilities.Tools == nil || init.Capabilities.Tools.ListChanged {
		t.Errorf("listChanged is declared though it was not asked for: %+v", init.Capabilities.Tools)
	}

	options := toolOptions()
	options.ToolsListChanged = true
	init, err = mcptest.NewClient(t, options).Initialize()
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if init.Capabilities.Tools == nil || !init.Capabilities.Tools.ListChanged {
		t.Errorf("listChanged is not declared: %+v", init.Capabilities.Tools)
	}
}

func TestOlderProtocolVersionsAreAccepted(t *testing.T) {
	for _, version := range []string{"2025-06-18", "2025-03-26", "2024-11-05"} {
		raw, err := mcptest.NewClient(t, toolOptions()).Call(protocol.MethodInitialize,
			map[string]interface{}{"protocolVersion": version})
		if err != nil {
			t.Fatalf("initialize %s: %v", version, err)
		}
		var init protocol.InitializeResponse
		if err := json.Unmarshal(raw, &init); err != nil {
			t.Fatal(err)
		}
		if init.ProtocolVersion != version {
			t.Errorf("asked for %s, got %s", version, init.ProtocolVersion)
		}
	}
}

func TestEmptyTextResultKeepsItsTextField(t *testing.T) {
	raw, err := mcptest.NewClient(t, toolOptions()).Call(protocol.MethodToolsCall,
		map[string]interface{}{"name": "empty"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if want := `{"content":[{"type":"text","text":""}]}`; string(raw) != want {
		t.Errorf("result = %s, want %s", raw, want)
	}
}

func TestResultWithoutContentHasAnEmptyContentArray(t *testing.T) {
	raw, err := mcptest.NewClient(t, toolOptions()).Call(protocol.MethodToolsCall,
		map[string]interface{}{"name": "nothing"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if want := `{"content":[]}`; string(raw) != want {
		t.Errorf("result = %s, want %s", raw, want)
	}
}

func TestFailedToolIsAResultWithIsError(t *testing.T) {
	result, err := mcptest.NewClient(t, toolOptions()).CallTool("fail", nil)
	if err != nil {
		t.Fatalf("a failed tool must not be a protocol error, got: %v", err)
	}
	if !result.IsError || len(result.Content) != 1 || result.Content[0].Text != "upstream said no" {
		t.Errorf("result = %+v", result)
	}
}

func TestProtocolErrorOfAHandlerKeepsItsCode(t *testing.T) {
	_, err := mcptest.NewClient(t, toolOptions()).CallTool("no_such_tool", nil)
	if rpcCode(err) != protocol.InvalidParams {
		t.Errorf("error = %v, want code %d", err, protocol.InvalidParams)
	}
	if err == nil || err.Error() != "Unknown tool: no_such_tool" {
		t.Errorf("message = %v", err)
	}
}

func TestErrorCodes(t *testing.T) {
	client := mcptest.NewClient(t, toolOptions())
	tests := []struct {
		name   string
		method string
		params interface{}
		want   int
	}{
		{"unknown method", "no/such", nil, protocol.MethodNotFound},
		{"capability that is not offered", protocol.MethodResourcesRead, map[string]string{"uri": "x"}, protocol.MethodNotFound},
		{"params of the wrong type", protocol.MethodToolsCall, "oops", protocol.InvalidParams},
		{"missing params", protocol.MethodToolsCall, nil, protocol.InvalidParams},
		{"unknown log level", protocol.MethodLoggingSetLevel, map[string]string{"level": "loud"}, protocol.InvalidParams},
		{"handler returned nothing", protocol.MethodToolsCall, map[string]string{"name": "nil"}, protocol.InternalError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.Call(tt.method, tt.params)
			if rpcCode(err) != tt.want {
				t.Errorf("error = %v, want code %d", err, tt.want)
			}
		})
	}
}

func TestPanicInAHandlerDoesNotStopTheServer(t *testing.T) {
	client := mcptest.NewClient(t, toolOptions())

	_, err := client.CallTool("panic", nil)
	if rpcCode(err) != protocol.InternalError {
		t.Fatalf("error = %v, want code %d", err, protocol.InternalError)
	}

	result, err := client.CallTool("echo", map[string]interface{}{"text": "still here"})
	if err != nil || result.Content[0].Text != "still here" {
		t.Errorf("call after the panic = %+v, %v", result, err)
	}
}

// runOnInput runs a server on the given input, which ends right after its
// last line, and returns the messages the server wrote, by id. Run must
// return on its own, the test fails if it does not.
func runOnInput(t *testing.T, options server.Options, input string) map[string]map[string]interface{} {
	t.Helper()
	var output bytes.Buffer
	options.Transport = transport.NewIOTransport(strings.NewReader(input), &output)
	srv := server.New(options)

	done := make(chan error, 1)
	go func() { done <- srv.Run() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not stop after its input ended")
	}

	messages := map[string]map[string]interface{}{}
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		if line == "" {
			continue
		}
		var msg map[string]interface{}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("server wrote a line that is not JSON: %q", line)
		}
		id, _ := json.Marshal(msg["id"])
		messages[string(id)] = msg
	}
	return messages
}

const (
	initializeLine = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"c","version":"1"},"capabilities":{}}}` + "\n"
	pingLine       = `{"jsonrpc":"2.0","id":9,"method":"ping"}` + "\n"
)

func callLine(id, tool string) string {
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"` + tool + `","arguments":{}}}` + "\n"
}

func TestAnswersAreSentWhenTheInputEndsRightAway(t *testing.T) {
	messages := runOnInput(t, toolOptions(), initializeLine+callLine("2", "slow"))

	if messages["1"]["result"] == nil {
		t.Errorf("no answer to initialize: %v", messages)
	}
	if messages["2"]["result"] == nil {
		t.Errorf("no answer to the slow call: %v", messages)
	}
}

func TestBadLineIsAnsweredAndReadingGoesOn(t *testing.T) {
	messages := runOnInput(t, toolOptions(), "{this is not json\n"+`[{"jsonrpc":"2.0","id":7,"method":"ping"}]`+"\n"+pingLine)

	rejected, _ := messages["null"]["error"].(map[string]interface{})
	if rejected == nil {
		t.Fatalf("no error answer with a null id: %v", messages)
	}
	if messages["9"]["result"] == nil {
		t.Errorf("the ping after the bad lines was not answered: %v", messages)
	}
}

func TestInputThatEndsInsideAMessageStopsTheServer(t *testing.T) {
	messages := runOnInput(t, toolOptions(), pingLine+`{"jsonrpc":"2.0","id":2,"meth`)

	if messages["9"]["result"] == nil {
		t.Errorf("the ping was not answered: %v", messages)
	}
	rejected, _ := messages["null"]["error"].(map[string]interface{})
	if rejected == nil || rejected["code"] != float64(protocol.ParseError) {
		t.Errorf("the cut-off message was not answered with a parse error: %v", messages)
	}
}

func TestCancelRightAfterItsRequestIsNotLost(t *testing.T) {
	start := time.Now()
	messages := runOnInput(t, toolOptions(), callLine("5", "wait")+
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`+"\n")

	if _, answered := messages["5"]; answered {
		t.Errorf("a cancelled request was answered: %v", messages["5"])
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("the cancel did not reach the handler, the call ran for %v", elapsed)
	}
}

func TestCancelledCallIsNotWaitedForWhenTheInputEnds(t *testing.T) {
	start := time.Now()
	messages := runOnInput(t, toolOptions(), callLine("5", "deaf")+
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`+"\n")

	if _, answered := messages["5"]; answered {
		t.Errorf("a cancelled request was answered: %v", messages["5"])
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Run waited %v for a call that the client had cancelled", elapsed)
	}
}

func TestCallThatDoesNotEndIsLeftAfterTheLimit(t *testing.T) {
	start := time.Now()
	messages := runOnInput(t, toolOptions(), callLine("5", "deaf"))

	if _, answered := messages["5"]; answered {
		t.Errorf("the call was answered: %v", messages["5"])
	}
	if elapsed := time.Since(start); elapsed < 1500*time.Millisecond || elapsed > 3*time.Second {
		t.Errorf("Run returned %v after the input ended, want about 2s", elapsed)
	}
}

func TestOpenElicitationEndsWhenTheInputEnds(t *testing.T) {
	input, client := io.Pipe()
	output := &lockedBuffer{}
	options := toolOptions()
	options.Transport = transport.NewIOTransport(input, output)
	srv := server.New(options)

	done := make(chan error, 1)
	go func() { done <- srv.Run() }()

	client.Write([]byte(strings.Replace(initializeLine, `"capabilities":{}`, `"capabilities":{"elicitation":{}}`, 1) + callLine("2", "ask")))
	for deadline := time.Now().Add(2 * time.Second); !strings.Contains(output.String(), "elicitation/create"); {
		if time.Now().After(deadline) {
			t.Fatalf("the tool did not ask, the server wrote: %s", output.String())
		}
		time.Sleep(5 * time.Millisecond)
	}

	start := time.Now()
	client.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not stop after its input ended")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Run waited %v for an elicitation that could not be answered", elapsed)
	}
	if written := output.String(); !strings.Contains(written, `"isError":true`) || !strings.Contains(written, "the client closed the connection") {
		t.Errorf("the call did not end with the error of the elicitation, the server wrote: %s", written)
	}
}

// lockedBuffer lets the test read the log while goroutines may still write.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	captured := &lockedBuffer{}
	log.SetOutput(captured)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return captured
}

const secretCall = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"text":"TOP-SECRET-CONTENT"}}}` + "\n"

func TestLogHasOneLinePerRequestAndNoPayload(t *testing.T) {
	t.Setenv("MCP_LOG_PAYLOADS", "")
	captured := captureLog(t)

	runOnInput(t, toolOptions(), secretCall+callLine("4", "fail"))

	logged := captured.String()
	if strings.Contains(logged, "TOP-SECRET-CONTENT") {
		t.Errorf("the log holds the arguments or the result of a call:\n%s", logged)
	}
	if !strings.Contains(logged, "MCP tools/call echo: ok") {
		t.Errorf("no line for the echo call:\n%s", logged)
	}
	if !strings.Contains(logged, "MCP tools/call fail: tool error") {
		t.Errorf("no line for the failed call:\n%s", logged)
	}
	if strings.Contains(logged, "upstream said no") {
		t.Errorf("the log holds the text of a tool error:\n%s", logged)
	}
}

func TestLogHasPayloadsWhenAskedFor(t *testing.T) {
	t.Setenv("MCP_LOG_PAYLOADS", "1")
	captured := captureLog(t)

	runOnInput(t, toolOptions(), secretCall)

	if logged := captured.String(); strings.Count(logged, "TOP-SECRET-CONTENT") < 2 {
		t.Errorf("want the request and the answer in the log, got:\n%s", logged)
	}
}

type greetArgs struct {
	Name  string `json:"name" description:"Who to greet"`
	Times int    `json:"times,omitempty"`
}

func TestTypedToolOverTheProtocol(t *testing.T) {
	tools := handler.NewTools()
	handler.AddTool(tools, protocol.Tool{Name: "greet", Description: "Greets"},
		func(ctx context.Context, args greetArgs) (*protocol.CallToolResponse, error) {
			text := strings.TrimSpace(strings.Repeat("hello "+args.Name+" ", args.Times+1))
			return &protocol.CallToolResponse{Content: []protocol.ToolContent{{Type: "text", Text: text}}}, nil
		})
	registry := handler.NewHandlerRegistry()
	registry.RegisterToolHandler(tools)
	client := mcptest.NewClient(t, server.Options{Name: "typed", Version: "1.0.0", Registry: registry})

	listed, err := client.ListTools()
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListTools = %+v, %v", listed, err)
	}
	wantSchema := `{"properties":{"name":{"description":"Who to greet","type":"string"},"times":{"type":"integer"}},"required":["name"],"type":"object"}`
	if string(listed[0].InputSchema) != wantSchema {
		t.Errorf("schema = %s\nwant     %s", listed[0].InputSchema, wantSchema)
	}

	result, err := client.CallTool("greet", map[string]interface{}{"name": "ann", "times": 1})
	if err != nil || result.IsError || result.Content[0].Text != "hello ann hello ann" {
		t.Errorf("call = %+v, %v", result, err)
	}

	// Arguments that do not fit come back as a tool result the model can read.
	result, err = client.CallTool("greet", map[string]interface{}{"name": "ann", "times": "two"})
	if err != nil {
		t.Fatalf("bad arguments must not be a protocol error, got: %v", err)
	}
	want := `invalid arguments for tool "greet": argument "times" must be an integer, got a string`
	if !result.IsError || result.Content[0].Text != want {
		t.Errorf("result = %+v\nwant error text %s", result, want)
	}

	// An unknown tool is a protocol error.
	if _, err := client.CallTool("nope", nil); rpcCode(err) != protocol.InvalidParams {
		t.Errorf("unknown tool: error = %v, want code %d", err, protocol.InvalidParams)
	}
}
