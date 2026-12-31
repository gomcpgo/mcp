package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gomcpgo/mcp/pkg/protocol"
	"github.com/gomcpgo/mcp/pkg/server"
)

type tenantKey struct{}

// newHTTPServer serves the test tools over HTTP, behind a check of the
// caller like the one a program would put in front: it takes the tenant
// from a header and puts it into the context.
func newHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	mcp := server.New(toolOptions()).HTTPHandler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), tenantKey{}, r.Header.Get("X-Tenant"))
		mcp.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// post sends one message and returns the status and the body.
func post(t *testing.T, ts *httptest.Server, body string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(answer)
}

type httpAnswer struct {
	ID     interface{}     `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *protocol.Error `json:"error"`
}

func decodeAnswer(t *testing.T, body string) httpAnswer {
	t.Helper()
	var answer httpAnswer
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatalf("answer is not JSON: %q", body)
	}
	return answer
}

func TestHTTPInitializeListAndCall(t *testing.T) {
	ts := newHTTPServer(t)

	status, body := post(t, ts, strings.TrimSpace(initializeLine), nil)
	if status != http.StatusOK {
		t.Fatalf("initialize: status %d, body %s", status, body)
	}
	var init protocol.InitializeResponse
	if err := json.Unmarshal(decodeAnswer(t, body).Result, &init); err != nil {
		t.Fatal(err)
	}
	if init.ServerInfo.Name != "test-server" || init.ProtocolVersion != "2025-11-25" {
		t.Errorf("initialize answer = %+v", init)
	}

	status, body = post(t, ts, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		map[string]string{"MCP-Protocol-Version": "2025-11-25"})
	if status != http.StatusOK || !strings.Contains(body, `"name":"echo"`) {
		t.Errorf("tools/list: status %d, body %s", status, body)
	}

	status, body = post(t, ts, `{"jsonrpc":"2.0","id":"abc","method":"tools/call","params":{"name":"echo","arguments":{"text":"hello"}}}`, nil)
	answer := decodeAnswer(t, body)
	if status != http.StatusOK || answer.ID != "abc" || string(answer.Result) != `{"content":[{"type":"text","text":"hello"}]}` {
		t.Errorf("tools/call: status %d, body %s", status, body)
	}
}

// Over HTTP without a stream the server can not send the notification, so it
// must not promise one.
func TestHTTPDoesNotDeclareToolsListChanged(t *testing.T) {
	options := toolOptions()
	options.ToolsListChanged = true
	ts := httptest.NewServer(server.New(options).HTTPHandler())
	defer ts.Close()

	_, body := post(t, ts, strings.TrimSpace(initializeLine), nil)
	if strings.Contains(body, "listChanged") {
		t.Errorf("listChanged is declared over HTTP: %s", body)
	}
}

func TestHTTPContextOfTheRequestReachesTheHandler(t *testing.T) {
	ts := newHTTPServer(t)

	_, body := post(t, ts, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tenant"}}`,
		map[string]string{"X-Tenant": "acme"})
	if !strings.Contains(body, `"text":"acme"`) {
		t.Errorf("the handler did not see the value of the request's context: %s", body)
	}
}

func TestHTTPErrorsOfACallAreAnswersNotHTTPErrors(t *testing.T) {
	ts := newHTTPServer(t)

	status, body := post(t, ts, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fail"}}`, nil)
	if status != http.StatusOK || !strings.Contains(body, `"isError":true`) {
		t.Errorf("failed tool: status %d, body %s", status, body)
	}

	status, body = post(t, ts, `{"jsonrpc":"2.0","id":2,"method":"no/such"}`, nil)
	if answer := decodeAnswer(t, body); status != http.StatusOK || answer.Error == nil || answer.Error.Code != protocol.MethodNotFound {
		t.Errorf("unknown method: status %d, body %s", status, body)
	}

	status, body = post(t, ts, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"panic"}}`, nil)
	if answer := decodeAnswer(t, body); status != http.StatusOK || answer.Error == nil || answer.Error.Code != protocol.InternalError {
		t.Errorf("panic: status %d, body %s", status, body)
	}
}

func TestHTTPNotificationIsAccepted(t *testing.T) {
	ts := newHTTPServer(t)

	status, body := post(t, ts, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if status != http.StatusAccepted || body != "" {
		t.Errorf("status %d, body %q, want 202 and no body", status, body)
	}
}

func TestHTTPRefusals(t *testing.T) {
	ts := newHTTPServer(t)
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	tests := []struct {
		name       string
		body       string
		headers    map[string]string
		wantStatus int
		wantCode   int
	}{
		{"body that is not JSON", "{not json", nil, http.StatusBadRequest, protocol.ParseError},
		{"batch", "[" + ping + "]", nil, http.StatusBadRequest, protocol.InvalidRequest},
		{"wrong JSON-RPC version", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, nil, http.StatusBadRequest, protocol.InvalidRequest},
		{"unsupported protocol version", ping, map[string]string{"MCP-Protocol-Version": "1999-01-01"}, http.StatusBadRequest, protocol.InvalidRequest},
		{"body that is too large", `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", 4<<20) + `"}}`, nil, http.StatusRequestEntityTooLarge, protocol.InvalidRequest},
		{"request of a web page", ping, map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden, protocol.InvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := post(t, ts, tt.body, tt.headers)
			answer := decodeAnswer(t, body)
			if status != tt.wantStatus || answer.Error == nil || answer.Error.Code != tt.wantCode || answer.ID != nil {
				t.Errorf("status %d, body %s, want status %d and code %d with no id", status, body, tt.wantStatus, tt.wantCode)
			}
		})
	}
}

func TestHTTPOnlyPostIsAllowed(t *testing.T) {
	ts := newHTTPServer(t)

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(method, ts.URL, nil)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: status %d, want 405", method, resp.StatusCode)
		}
	}
}
