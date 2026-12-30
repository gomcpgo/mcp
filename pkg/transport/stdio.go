package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"sync"

	"github.com/gomcpgo/mcp/pkg/protocol"
)

// StdioTransport speaks MCP over a reader and a writer, one JSON message per
// line. It is normally standard input and output.
type StdioTransport struct {
	reader    *bufio.Reader
	requests  chan *protocol.Request
	responses chan *protocol.Response
	errors    chan error
	done      chan struct{}
	stopOnce  sync.Once

	// writeMu keeps the messages of two goroutines from mixing.
	writeMu sync.Mutex
	encoder *json.Encoder
}

func NewStdioTransport() *StdioTransport {
	return NewIOTransport(os.Stdin, os.Stdout)
}

// NewIOTransport is the stdio transport over any reader and writer, for
// example two pipes in a test.
func NewIOTransport(r io.Reader, w io.Writer) *StdioTransport {
	return &StdioTransport{
		reader:    bufio.NewReader(r),
		encoder:   json.NewEncoder(w),
		requests:  make(chan *protocol.Request),
		responses: make(chan *protocol.Response),
		errors:    make(chan error),
		done:      make(chan struct{}),
	}
}

func (t *StdioTransport) Start(ctx context.Context) error {
	go t.readLoop()
	go func() {
		select {
		case <-ctx.Done():
			t.Stop(ctx)
		case <-t.done:
		}
	}()
	return nil
}

// Stop closes the transport for writing. The end of the input does not stop
// it: Receive and Responses are closed then, and answers can still be sent
// until Stop is called.
func (t *StdioTransport) Stop(_ context.Context) error {
	t.stopOnce.Do(func() { close(t.done) })
	return nil
}

func (t *StdioTransport) Send(response *protocol.Response) error {
	return t.write(response)
}

func (t *StdioTransport) SendNotification(notification *protocol.Notification) error {
	return t.write(notification)
}

func (t *StdioTransport) SendRequest(request *protocol.Request) error {
	return t.write(request)
}

func (t *StdioTransport) write(message interface{}) error {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()

	select {
	case <-t.done:
		return fmt.Errorf("transport is closed")
	default:
	}
	return t.encoder.Encode(message)
}

func (t *StdioTransport) Receive() <-chan *protocol.Request {
	return t.requests
}

func (t *StdioTransport) Responses() <-chan *protocol.Response {
	return t.responses
}

func (t *StdioTransport) Errors() <-chan error {
	return t.errors
}

// readLoop reads one message per line until the input ends, then closes the
// two inbound channels. A line that is not a valid message is answered with
// an error and reading goes on with the next line.
func (t *StdioTransport) readLoop() {
	defer close(t.requests)
	defer close(t.responses)

	for {
		line, err := t.reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && !t.route(line) {
			return
		}
		if err != nil {
			if err != io.EOF {
				t.reportError(fmt.Errorf("read error: %w", err))
			}
			return
		}
	}
}

// route hands one message to the requests or the responses channel. A
// message with a `method` key is a request or a notification, one with
// `result` or `error` is a response to a request the server sent. It returns
// false when the transport was stopped.
func (t *StdioTransport) route(line []byte) bool {
	var peek struct {
		JSONRPC string          `json:"jsonrpc"`
		Method  *string         `json:"method"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(line, &peek); err != nil {
		code := protocol.ParseError
		if json.Valid(line) {
			// Valid JSON of the wrong shape, for example a batch array.
			code = protocol.InvalidRequest
		}
		t.reject(code, fmt.Errorf("decode error: %w", err))
		return true
	}
	if peek.JSONRPC != "2.0" {
		t.reject(protocol.InvalidRequest, fmt.Errorf("invalid JSON-RPC version: %q", peek.JSONRPC))
		return true
	}

	if peek.Method != nil {
		var request protocol.Request
		if err := json.Unmarshal(line, &request); err != nil {
			t.reject(protocol.InvalidRequest, fmt.Errorf("decode request: %w", err))
			return true
		}
		select {
		case t.requests <- &request:
			return true
		case <-t.done:
			return false
		}
	}

	if len(peek.Result) == 0 && len(peek.Error) == 0 {
		t.reject(protocol.InvalidRequest, fmt.Errorf("message has no method, result, or error"))
		return true
	}
	var response protocol.Response
	if err := json.Unmarshal(line, &response); err != nil {
		t.reject(protocol.InvalidRequest, fmt.Errorf("decode response: %w", err))
		return true
	}
	select {
	case t.responses <- &response:
		return true
	case <-t.done:
		return false
	}
}

// reject answers a message that could not be read. The id of such a message
// is not known, so the answer carries a null id as JSON-RPC asks.
func (t *StdioTransport) reject(code int, err error) {
	t.reportError(err)
	if sendErr := t.write(&protocol.Response{
		JSONRPC: "2.0",
		Error:   &protocol.Error{Code: code, Message: err.Error()},
	}); sendErr != nil {
		log.Printf("transport: could not answer a bad message: %v", sendErr)
	}
}

// reportError pushes err onto the errors channel if a receiver is ready,
// otherwise logs it.
func (t *StdioTransport) reportError(err error) {
	select {
	case t.errors <- err:
	default:
		log.Printf("transport: %v", err)
	}
}
