// Package mcptest runs an MCP server in memory and talks to it the way a
// client does, so a test covers the whole path over the protocol.
package mcptest

import (
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/gomcpgo/mcp/pkg/protocol"
	"github.com/gomcpgo/mcp/pkg/server"
	"github.com/gomcpgo/mcp/pkg/transport"
)

// Client is a test client connected to one running server.
type Client struct {
	writeMu sync.Mutex
	encoder *json.Encoder

	mu      sync.Mutex
	nextID  int
	pending map[int]chan message // nil once the server has stopped
}

// message is what the server sends: an answer, or a notification or request
// of its own.
type message struct {
	ID     *float64        `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *protocol.Error `json:"error"`
}

// NewClient starts a server with the given options and returns a client
// connected to it over two pipes in memory. The Transport in the options is
// replaced. The server is stopped when the test ends.
func NewClient(t testing.TB, options server.Options) *Client {
	t.Helper()

	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()

	options.Transport = transport.NewIOTransport(serverIn, serverOut)
	srv := server.New(options)

	c := &Client{
		encoder: json.NewEncoder(clientOut),
		pending: make(map[int]chan message),
	}

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := srv.Run(); err != nil {
			t.Errorf("server stopped with an error: %v", err)
		}
		serverOut.Close()
	}()
	go c.readLoop(clientIn)

	t.Cleanup(func() {
		clientOut.Close()
		<-stopped
	})
	return c
}

// Initialize does the handshake a client does first: the initialize request
// and the initialized notification.
func (c *Client) Initialize() (*protocol.InitializeResponse, error) {
	var result protocol.InitializeResponse
	err := c.callInto(&result, protocol.MethodInitialize, protocol.InitializeRequest{
		ProtocolVersion: protocol.Version,
		ClientInfo:      protocol.ClientInfo{Name: "mcptest", Version: "1.0.0"},
	})
	if err != nil {
		return nil, err
	}
	notification, err := protocol.NewNotification(protocol.NotificationInitialized, nil)
	if err != nil {
		return nil, err
	}
	return &result, c.send(notification)
}

// ListTools returns the tools the server offers.
func (c *Client) ListTools() ([]protocol.Tool, error) {
	var result protocol.ListToolsResponse
	if err := c.callInto(&result, protocol.MethodToolsList, nil); err != nil {
		return nil, err
	}
	return result.Tools, nil
}

// CallTool calls one tool. A tool that fails gives a result with IsError
// set. The error is for a failure of the protocol, and is then a
// *protocol.Error.
func (c *Client) CallTool(name string, arguments map[string]interface{}) (*protocol.CallToolResponse, error) {
	var result protocol.CallToolResponse
	err := c.callInto(&result, protocol.MethodToolsCall, protocol.CallToolRequest{Name: name, Arguments: arguments})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// Call sends any request and returns the raw result. An error answer of the
// server is returned as a *protocol.Error.
func (c *Client) Call(method string, params interface{}) (json.RawMessage, error) {
	c.mu.Lock()
	if c.pending == nil {
		c.mu.Unlock()
		return nil, fmt.Errorf("%s: the server has stopped", method)
	}
	c.nextID++
	id := c.nextID
	answer := make(chan message, 1)
	c.pending[id] = answer
	c.mu.Unlock()

	request := protocol.Request{JSONRPC: "2.0", ID: id, Method: method}
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		request.Params = raw
	}
	if err := c.send(request); err != nil {
		return nil, err
	}

	msg, ok := <-answer
	if !ok {
		return nil, fmt.Errorf("%s: the server stopped before it answered", method)
	}
	if msg.Error != nil {
		return nil, msg.Error
	}
	return msg.Result, nil
}

func (c *Client) callInto(result interface{}, method string, params interface{}) error {
	raw, err := c.Call(method, params)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, result)
}

func (c *Client) send(v interface{}) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.encoder.Encode(v)
}

// readLoop hands each answer to the Call that waits for it. Notifications
// and requests of the server are read and dropped.
func (c *Client) readLoop(r io.Reader) {
	decoder := json.NewDecoder(r)
	for {
		var msg message
		if err := decoder.Decode(&msg); err != nil {
			break
		}
		if msg.Method != "" || msg.ID == nil {
			continue
		}
		c.mu.Lock()
		answer := c.pending[int(*msg.ID)]
		delete(c.pending, int(*msg.ID))
		c.mu.Unlock()
		if answer != nil {
			answer <- msg
		}
	}

	c.mu.Lock()
	for _, answer := range c.pending {
		close(answer)
	}
	c.pending = nil
	c.mu.Unlock()

	// Keep the pipe drained so the server never blocks on a write.
	io.Copy(io.Discard, r)
}
