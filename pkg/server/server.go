package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"reflect"
	"runtime/debug"
	"sync"
	"time"

	"github.com/gomcpgo/mcp/pkg/handler"
	"github.com/gomcpgo/mcp/pkg/protocol"
	"github.com/gomcpgo/mcp/pkg/transport"
)

// Server represents an MCP server instance
type Server struct {
	options   Options
	registry  *handler.HandlerRegistry
	transport transport.Transport
	tracker   *requestTracker

	// outbound correlates server-initiated requests (e.g. elicitation/create)
	// with the response the client sends back.
	outbound *outboundTracker

	// elicitMu serializes Server.Elicit so only one elicitation is on the
	// wire at a time per server instance. See docs/mcp-elicitation-plan.md.
	elicitMu sync.Mutex

	// clientCaps is the capabilities block the client sent during
	// initialize. Used by Server.Elicit to refuse calls when the client did
	// not advertise elicitation support.
	clientCapsMu sync.RWMutex
	clientCaps   *protocol.ClientCapabilities

	// logLevel is the minimum level at which LogMessage emits
	// notifications/message. Controlled by logging/setLevel. Defaults to
	// "info". Guarded by logMu.
	logMu    sync.RWMutex
	logLevel string

	// logPayloads writes every request and answer to the log in full. It is
	// off unless the environment variable MCP_LOG_PAYLOADS is 1, because the
	// messages can hold file contents and secrets. Without it the log has
	// one line per request.
	logPayloads bool
}

// handlerDrainTimeout is how long Run waits, after the input has ended, for
// requests that are still running, so that their answers are not lost.
const handlerDrainTimeout = 10 * time.Second

// New creates a new MCP server instance with the provided options
func New(options Options) *Server {
	// Start with default options
	defaultOpts := DefaultOptions()

	// Override with provided options
	if options.Name != "" {
		defaultOpts.Name = options.Name
	}
	if options.Title != "" {
		defaultOpts.Title = options.Title
	}
	if options.Version != "" {
		defaultOpts.Version = options.Version
	}
	if len(options.Icons) > 0 {
		defaultOpts.Icons = options.Icons
	}
	if options.WebsiteURL != "" {
		defaultOpts.WebsiteURL = options.WebsiteURL
	}
	if options.Instructions != "" {
		defaultOpts.Instructions = options.Instructions
	}
	if options.Registry != nil {
		defaultOpts.Registry = options.Registry
	}
	if options.Transport != nil {
		defaultOpts.Transport = options.Transport
	}

	return &Server{
		options:   defaultOpts,
		registry:  defaultOpts.Registry,
		transport: defaultOpts.Transport,
		tracker:   newRequestTracker(),
		outbound:  newOutboundTracker(),
		logLevel:  protocol.LogLevelInfo,

		logPayloads: os.Getenv("MCP_LOG_PAYLOADS") == "1",
	}
}

// Run starts the server and handles requests
func (s *Server) Run() error {
	ctx := context.Background()

	// Start transport
	if err := s.transport.Start(ctx); err != nil {
		return fmt.Errorf("failed to start transport: %w", err)
	}
	defer s.transport.Stop(ctx)

	// Requests run in goroutines of their own. When the input ends, the ones
	// still running get the chance to answer before the transport stops.
	var running sync.WaitGroup
	defer waitForHandlers(&running)

	// Process requests and client responses
	for {
		select {
		case err := <-s.transport.Errors():
			log.Printf("Transport error: %v", err)
			continue

		case req := <-s.transport.Receive():
			if req == nil {
				log.Printf("Input ended, shutting down")
				return nil
			}

			s.handleMessage(ctx, req, &running)

		case resp := <-s.transport.Responses():
			if resp == nil {
				log.Printf("Input ended, shutting down")
				return nil
			}
			// Route to the outbound tracker so whichever goroutine called
			// Server.Elicit (or any future server→client request) unblocks.
			s.outbound.resolve(resp.ID, resp)
		}
	}
}

// waitForHandlers returns when all running requests are done, or after
// handlerDrainTimeout.
func waitForHandlers(running *sync.WaitGroup) {
	done := make(chan struct{})
	go func() {
		running.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(handlerDrainTimeout):
		log.Printf("Requests still running %v after the input ended, leaving without their answers", handlerDrainTimeout)
	}
}

// handleMessage takes one message off the read loop. It must not block on a
// handler, so a request gets a goroutine of its own. Notifications are
// handled in place, and a request is registered here and not in its
// goroutine, so that a notifications/cancelled that follows a request
// directly always finds it.
func (s *Server) handleMessage(parent context.Context, req *protocol.Request, running *sync.WaitGroup) {
	if s.logPayloads {
		log.Printf("MCP server req received:\n%v\n", truncatedJSON(req))
	}

	// Notifications (no id) do not receive a response.
	if req.ID == nil {
		s.handleNotification(req)
		return
	}

	// Give the handler a cancellable context so an inbound
	// notifications/cancelled for this ID can stop it mid-flight.
	ctx, cancel := s.tracker.register(parent, req.ID)
	run := func() {
		defer func() {
			cancel()
			s.tracker.unregister(req.ID)
		}()
		s.handleRequest(ctx, req)
	}

	// initialize is answered in place, so that no later request overtakes it.
	if req.Method == protocol.MethodInitialize {
		run()
		return
	}

	running.Add(1)
	go func() {
		defer running.Done()
		run()
	}()
}

// handleRequest runs one request and sends its answer.
func (s *Server) handleRequest(ctx context.Context, req *protocol.Request) {
	start := time.Now()

	// If the client attached `_meta.progressToken`, inject a reporter bound
	// to that token so ProgressReporterFromContext(ctx).Report(...) in the
	// handler becomes an outbound notifications/progress. No token → the
	// handler-package default no-op reporter is used.
	if token := extractProgressToken(req.Params); token != nil {
		reporter := &transportProgressReporter{
			sendNotification: s.SendNotification,
			token:            token,
		}
		ctx = handler.WithProgressReporter(ctx, reporter)
	}

	// Inject an Elicitor when the client declared elicitation support during
	// initialize. Otherwise leave ctx alone and handlers see the stub
	// returning ErrElicitationNotSupported.
	if s.clientSupportsElicitation() {
		ctx = handler.WithElicitor(ctx, serverElicitor{s: s})
	}

	result, err := s.dispatchSafely(ctx, req)
	if err == nil && isNilResult(result) {
		err = &protocol.Error{Code: protocol.InternalError, Message: "handler returned no result"}
	}

	// If the client cancelled mid-flight, the handler's result (or error) is
	// stale per MCP spec — suppress the response so we don't waste bytes or
	// confuse the client.
	if s.tracker.wasCancelled(req.ID) {
		logRequest(req, start, 0, "cancelled")
		return
	}

	if err != nil {
		// A handler chooses the code by returning a *protocol.Error. Any
		// other error is a fault of the server.
		var rpcErr *protocol.Error
		if !errors.As(err, &rpcErr) {
			rpcErr = &protocol.Error{Code: protocol.InternalError, Message: err.Error()}
		}
		s.sendError(req.ID, rpcErr)
		logRequest(req, start, 0, fmt.Sprintf("error %d", rpcErr.Code))
		return
	}

	s.sendResponse(req.ID, result)

	status := "ok"
	if toolResult, ok := result.(*protocol.CallToolResponse); ok && toolResult.IsError {
		status = "tool error"
	}
	size := 0
	if encoded, err := json.Marshal(result); err == nil {
		size = len(encoded)
	}
	logRequest(req, start, size, status)
}

// logRequest writes the one line that the log has per request. It names the
// method and the tool, never the arguments or the result.
func logRequest(req *protocol.Request, start time.Time, resultBytes int, status string) {
	name := req.Method
	if req.Method == protocol.MethodToolsCall {
		var call struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(req.Params, &call) == nil && call.Name != "" {
			name += " " + call.Name
		}
	}
	log.Printf("MCP %s: %s in %v, %d bytes in, %d bytes out",
		name, status, time.Since(start).Round(time.Millisecond), len(req.Params), resultBytes)
}

// dispatchSafely is dispatchRequest with a panic in a handler turned into an
// internal error, so that one bad call does not take the whole server down.
func (s *Server) dispatchSafely(ctx context.Context, req *protocol.Request) (result interface{}, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Panic while handling %s: %v\n%s", req.Method, r, debug.Stack())
			result = nil
			err = &protocol.Error{Code: protocol.InternalError, Message: fmt.Sprintf("internal error: %v", r)}
		}
	}()
	return s.dispatchRequest(ctx, req)
}

// isNilResult reports whether a handler returned nothing. A handler returns a
// typed pointer, so a plain comparison with nil is not enough.
func isNilResult(result interface{}) bool {
	if result == nil {
		return true
	}
	v := reflect.ValueOf(result)
	return v.Kind() == reflect.Ptr && v.IsNil()
}

// invalidParams is the error for params that do not parse: the client's
// mistake, not a fault of the server.
func invalidParams(what string, err error) *protocol.Error {
	return &protocol.Error{Code: protocol.InvalidParams, Message: fmt.Sprintf("invalid %s parameters: %v", what, err)}
}

// methodNotFound is the error for a method the server does not offer.
func methodNotFound(message string) *protocol.Error {
	return &protocol.Error{Code: protocol.MethodNotFound, Message: message}
}

// dispatchRequest routes a request to the appropriate handler based on method.
func (s *Server) dispatchRequest(ctx context.Context, req *protocol.Request) (interface{}, error) {
	switch req.Method {
	case protocol.MethodInitialize:
		return s.handleInitialize(ctx, req.Params)

	case protocol.MethodPing:
		return struct{}{}, nil

	case protocol.MethodLoggingSetLevel:
		var setReq protocol.SetLevelParams
		if err := json.Unmarshal(req.Params, &setReq); err != nil {
			return nil, invalidParams("logging/setLevel", err)
		}
		if protocol.LogLevelRank(setReq.Level) < 0 {
			return nil, &protocol.Error{Code: protocol.InvalidParams, Message: fmt.Sprintf("unknown log level %q", setReq.Level)}
		}
		s.logMu.Lock()
		s.logLevel = setReq.Level
		s.logMu.Unlock()
		return struct{}{}, nil

	case protocol.MethodToolsList:
		if s.registry.HasToolHandler() {
			return s.registry.GetToolHandler().ListTools(ctx)
		}
		return &protocol.ListToolsResponse{Tools: []protocol.Tool{}}, nil

	case protocol.MethodToolsCall:
		if !s.registry.HasToolHandler() {
			return nil, methodNotFound("tools not supported")
		}
		var toolReq protocol.CallToolRequest
		if err := json.Unmarshal(req.Params, &toolReq); err != nil {
			return nil, invalidParams("tool", err)
		}
		result, err := s.registry.GetToolHandler().CallTool(ctx, &toolReq)
		if err != nil {
			return toolFailure(err)
		}
		return result, nil

	case protocol.MethodResourcesList:
		if s.registry.HasResourceHandler() {
			return s.registry.GetResourceHandler().ListResources(ctx)
		}
		return &protocol.ListResourcesResponse{Resources: []protocol.Resource{}}, nil

	case protocol.MethodResourcesRead:
		if !s.registry.HasResourceHandler() {
			return nil, methodNotFound("resources not supported")
		}
		var resourceReq protocol.ReadResourceRequest
		if err := json.Unmarshal(req.Params, &resourceReq); err != nil {
			return nil, invalidParams("resource", err)
		}
		return s.registry.GetResourceHandler().ReadResource(ctx, &resourceReq)

	case protocol.MethodPromptsList:
		if s.registry.HasPromptHandler() {
			return s.registry.GetPromptHandler().ListPrompts(ctx)
		}
		return &protocol.ListPromptsResponse{Prompts: []protocol.Prompt{}}, nil

	case protocol.MethodPromptsGet:
		if !s.registry.HasPromptHandler() {
			return nil, methodNotFound("prompts not supported")
		}
		var promptReq protocol.GetPromptRequest
		if err := json.Unmarshal(req.Params, &promptReq); err != nil {
			return nil, invalidParams("prompt", err)
		}
		return s.registry.GetPromptHandler().GetPrompt(ctx, &promptReq)

	default:
		return nil, methodNotFound("unknown method: " + req.Method)
	}
}

// toolFailure turns an error from CallTool into what the client gets. A tool
// that fails is not a fault of the protocol: the spec wants it as a normal
// result with isError set, so that the model can read it and correct itself.
// A handler that does mean a protocol error (an unknown tool is -32602 in
// the spec) returns a *protocol.Error, which is passed on as it is.
func toolFailure(err error) (interface{}, error) {
	var rpcErr *protocol.Error
	if errors.As(err, &rpcErr) {
		return nil, rpcErr
	}
	return &protocol.CallToolResponse{
		Content: []protocol.ToolContent{{Type: "text", Text: err.Error()}},
		IsError: true,
	}, nil
}

// handleNotification dispatches server-directed notifications. Notifications
// never receive a response per JSON-RPC semantics.
func (s *Server) handleNotification(req *protocol.Request) {
	switch req.Method {
	case protocol.MethodInitialized, protocol.NotificationInitialized:
		log.Printf("Server initialized successfully")

	case protocol.NotificationCancelled:
		var params protocol.CancelledParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			log.Printf("Ignoring malformed notifications/cancelled: %v", err)
			return
		}
		if s.tracker.cancel(params.RequestID) {
			log.Printf("Request %v cancelled by client (reason: %q)", params.RequestID, params.Reason)
		} else {
			// No matching in-flight request; either it already completed or
			// the client sent a stale/unknown ID. Either is benign per spec.
			log.Printf("notifications/cancelled for unknown request id %v", params.RequestID)
		}

	default:
		log.Printf("Ignoring unknown notification: %s", req.Method)
	}
}

// handleInitialize processes initialization requests
func (s *Server) handleInitialize(_ context.Context, params json.RawMessage) (*protocol.InitializeResponse, error) {
	var initReq protocol.InitializeRequest
	if err := json.Unmarshal(params, &initReq); err != nil {
		return nil, invalidParams("initialization", err)
	}

	// Remember the client's capabilities so Server.Elicit (and any future
	// server→client calls) can refuse politely when the client didn't
	// advertise the matching capability.
	s.clientCapsMu.Lock()
	caps := initReq.Capabilities
	s.clientCaps = &caps
	s.clientCapsMu.Unlock()

	capabilities := protocol.Capabilities{
		// Logging is always advertised: the server may or may not emit
		// notifications/message, but supporting logging/setLevel costs
		// nothing, so every server exposes the capability.
		Logging: &protocol.LoggingInfo{},
	}
	if s.registry.HasToolHandler() {
		capabilities.Tools = &protocol.ToolsInfo{}
	}
	if s.registry.HasResourceHandler() {
		capabilities.Resources = &protocol.ResourcesInfo{}
	}
	if s.registry.HasPromptHandler() {
		capabilities.Prompts = &protocol.PromptsInfo{}
	}

	return &protocol.InitializeResponse{
		ProtocolVersion: protocol.NegotiateVersion(initReq.ProtocolVersion),
		ServerInfo: protocol.ServerInfo{
			Name:       s.options.Name,
			Title:      s.options.Title,
			Version:    s.options.Version,
			Icons:      s.options.Icons,
			WebsiteURL: s.options.WebsiteURL,
		},
		Capabilities: capabilities,
		Instructions: s.options.Instructions,
	}, nil
}

// SendNotification sends a server-initiated notification to the client.
// Used for events like notifications/tools/list_changed, notifications/progress,
// notifications/message (logging), etc.
func (s *Server) SendNotification(method string, params interface{}) error {
	notification, err := protocol.NewNotification(method, params)
	if err != nil {
		return fmt.Errorf("failed to build notification: %w", err)
	}
	return s.transport.SendNotification(notification)
}

// LogMessage emits a notifications/message if level is at or above the
// server's current threshold (controlled by logging/setLevel, default
// "info"). Unknown levels are silently dropped. loggerName is optional.
func (s *Server) LogMessage(level, loggerName string, data interface{}) error {
	msgRank := protocol.LogLevelRank(level)
	if msgRank < 0 {
		return nil
	}
	s.logMu.RLock()
	threshold := s.logLevel
	s.logMu.RUnlock()
	if msgRank < protocol.LogLevelRank(threshold) {
		return nil
	}
	return s.SendNotification(protocol.NotificationMessage, protocol.LogMessageParams{
		Level:  level,
		Logger: loggerName,
		Data:   data,
	})
}

// sendResponse sends a successful response
func (s *Server) sendResponse(id interface{}, result interface{}) {
	response := &protocol.Response{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}

	if s.logPayloads {
		log.Printf("MCP server response:\n%v\n", truncatedJSON(response))
	}
	if err := s.transport.Send(response); err != nil {
		log.Printf("Error sending response: %v", err)
	}
}

// sendError sends an error response
func (s *Server) sendError(id interface{}, rpcErr *protocol.Error) {
	response := &protocol.Response{
		JSONRPC: "2.0",
		ID:      id,
		Error:   rpcErr,
	}

	if s.logPayloads {
		log.Printf("MCP server error response:\n%v\n", truncatedJSON(response))
	}
	if err := s.transport.Send(response); err != nil {
		log.Printf("Error sending error response: %v", err)
	}
}
