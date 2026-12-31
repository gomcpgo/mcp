package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"runtime/debug"
	"sync"
	"time"

	"github.com/gomcpgo/mcp/pkg/handler"
	"github.com/gomcpgo/mcp/pkg/protocol"
	"github.com/gomcpgo/mcp/pkg/transport"
)

// session is the state of one connection to a client. What is the same for
// all clients (name, version, registry, instructions) stays in Server.
type session struct {
	server    *Server
	transport transport.Transport

	// tracker holds the requests of the client that are still running, so
	// that a notifications/cancelled can stop them.
	tracker *requestTracker

	// outbound correlates server-initiated requests (e.g. elicitation/create)
	// with the response the client sends back.
	outbound *outboundTracker

	// inputEnded is closed when the input of the connection has ended. No
	// answer of the client can arrive after that.
	inputEnded chan struct{}

	// elicitMu serializes elicit so only one elicitation is on the wire at a
	// time per connection.
	elicitMu sync.Mutex

	// client is what the client sent during initialize: its name and version,
	// and its capabilities. Nil before initialize.
	clientMu sync.RWMutex
	client   *protocol.InitializeRequest

	// logLevel is the minimum level at which logMessage emits
	// notifications/message. Controlled by logging/setLevel. Defaults to
	// "info". Guarded by logMu.
	logMu    sync.RWMutex
	logLevel string
}

func newSession(server *Server, t transport.Transport) *session {
	return &session{
		server:     server,
		transport:  t,
		tracker:    newRequestTracker(),
		outbound:   newOutboundTracker(),
		inputEnded: make(chan struct{}),
		logLevel:   protocol.LogLevelInfo,
	}
}

// handlerDrainTimeout is how long run waits, after the input has ended, for
// requests that are still running, so that their answers are not lost. It is
// short because a client that stops a server closes its input and kills the
// process soon after: Run has to return before that, or the code of the
// program after Run (its cleanup) never runs.
const handlerDrainTimeout = 2 * time.Second

// run serves the connection until its input ends.
func (ss *session) run() error {
	ctx := context.Background()

	// Start transport
	if err := ss.transport.Start(ctx); err != nil {
		return fmt.Errorf("failed to start transport: %w", err)
	}
	defer ss.transport.Stop(ctx)

	// Requests run in goroutines of their own. When the input ends, the ones
	// still running get the chance to answer before the transport stops.
	defer ss.waitForAnswers()
	defer close(ss.inputEnded)

	// Process requests and client responses
	for {
		select {
		case err := <-ss.transport.Errors():
			log.Printf("Transport error: %v", err)
			continue

		case req := <-ss.transport.Receive():
			if req == nil {
				log.Printf("Input ended, shutting down")
				return nil
			}

			ss.handleMessage(ctx, req)

		case resp := <-ss.transport.Responses():
			if resp == nil {
				log.Printf("Input ended, shutting down")
				return nil
			}
			// Route to the outbound tracker so whichever goroutine called
			// elicit (or any future server→client request) unblocks.
			ss.outbound.resolve(resp.ID, resp)
		}
	}
}

// waitForAnswers returns when no request is running whose answer the client
// still waits for, or after handlerDrainTimeout. A request that the client
// has cancelled is not waited for: its answer is not sent anyway.
func (ss *session) waitForAnswers() {
	limit := time.After(handlerDrainTimeout)
	for ss.tracker.awaited() > 0 {
		select {
		case <-ss.tracker.finished:
		case <-limit:
			log.Printf("Requests still running %v after the input ended, leaving without their answers", handlerDrainTimeout)
			return
		}
	}
}

// handleMessage takes one message off the read loop. It must not block on a
// handler, so a request gets a goroutine of its own. Notifications are
// handled in place, and a request is registered here and not in its
// goroutine, so that a notifications/cancelled that follows a request
// directly always finds it.
func (ss *session) handleMessage(parent context.Context, req *protocol.Request) {
	if ss.server.logPayloads {
		log.Printf("MCP server req received:\n%v\n", truncatedJSON(req))
	}

	// Notifications (no id) do not receive a response.
	if req.ID == nil {
		ss.handleNotification(req)
		return
	}

	// Give the handler a cancellable context so an inbound
	// notifications/cancelled for this ID can stop it mid-flight.
	ctx, cancel := ss.tracker.register(parent, req.ID)
	run := func() {
		defer func() {
			cancel()
			ss.tracker.unregister(req.ID)
		}()
		ss.handleRequest(ctx, req)
	}

	// initialize is answered in place, so that no later request overtakes it.
	if req.Method == protocol.MethodInitialize {
		run()
		return
	}

	go run()
}

// handleRequest runs one request and sends its answer over the transport.
func (ss *session) handleRequest(ctx context.Context, req *protocol.Request) {
	start := time.Now()

	// If the client attached `_meta.progressToken`, inject a reporter bound
	// to that token so ProgressReporterFromContext(ctx).Report(...) in the
	// handler becomes an outbound notifications/progress. No token → the
	// handler-package default no-op reporter is used.
	if token := extractProgressToken(req.Params); token != nil {
		reporter := &transportProgressReporter{
			sendNotification: ss.sendNotification,
			token:            token,
		}
		ctx = handler.WithProgressReporter(ctx, reporter)
	}

	// Inject an Elicitor when the client declared elicitation support during
	// initialize. Otherwise leave ctx alone and handlers see the stub
	// returning ErrElicitationNotSupported.
	if ss.clientSupportsElicitation() {
		ctx = handler.WithElicitor(ctx, sessionElicitor{ss: ss})
	}

	result, rpcErr := ss.answer(ctx, req)

	// If the client cancelled mid-flight, the handler's result (or error) is
	// stale per MCP spec — suppress the response so we don't waste bytes or
	// confuse the client.
	if ss.tracker.wasCancelled(req.ID) {
		logRequest(req, start, "cancelled", 0)
		return
	}

	if rpcErr != nil {
		ss.sendError(req.ID, rpcErr)
	} else {
		ss.sendResponse(req.ID, result)
	}
	status, size := answerStatus(result, rpcErr)
	logRequest(req, start, status, size)
}

// answer runs one request and returns its result or its error. It sends
// nothing itself.
func (ss *session) answer(ctx context.Context, req *protocol.Request) (interface{}, *protocol.Error) {
	if client := ss.clientInfo(); client != nil {
		ctx = handler.WithClientInfo(ctx, *client)
	}

	result, err := ss.dispatchSafely(ctx, req)
	if err == nil && isNilResult(result) {
		err = &protocol.Error{Code: protocol.InternalError, Message: "handler returned no result"}
	}
	if err != nil {
		// A handler chooses the code by returning a *protocol.Error. Any
		// other error is a fault of the server.
		var rpcErr *protocol.Error
		if !errors.As(err, &rpcErr) {
			rpcErr = &protocol.Error{Code: protocol.InternalError, Message: err.Error()}
		}
		return nil, rpcErr
	}
	return result, nil
}

// answerStatus is the status word and the size of an answer for the log.
func answerStatus(result interface{}, rpcErr *protocol.Error) (status string, size int) {
	if rpcErr != nil {
		return fmt.Sprintf("error %d", rpcErr.Code), 0
	}
	status = "ok"
	if toolResult, ok := result.(*protocol.CallToolResponse); ok && toolResult.IsError {
		status = "tool error"
	}
	if encoded, err := json.Marshal(result); err == nil {
		size = len(encoded)
	}
	return status, size
}

// logRequest writes the one line that the log has per request. It names the
// method and the tool, never the arguments or the result.
func logRequest(req *protocol.Request, start time.Time, status string, resultBytes int) {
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
func (ss *session) dispatchSafely(ctx context.Context, req *protocol.Request) (result interface{}, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Panic while handling %s: %v\n%s", req.Method, r, debug.Stack())
			result = nil
			err = &protocol.Error{Code: protocol.InternalError, Message: fmt.Sprintf("internal error: %v", r)}
		}
	}()
	return ss.dispatchRequest(ctx, req)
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
func (ss *session) dispatchRequest(ctx context.Context, req *protocol.Request) (interface{}, error) {
	registry := ss.server.registry

	switch req.Method {
	case protocol.MethodInitialize:
		return ss.handleInitialize(req.Params)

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
		ss.logMu.Lock()
		ss.logLevel = setReq.Level
		ss.logMu.Unlock()
		return struct{}{}, nil

	case protocol.MethodToolsList:
		if registry.HasToolHandler() {
			return registry.GetToolHandler().ListTools(ctx)
		}
		return &protocol.ListToolsResponse{Tools: []protocol.Tool{}}, nil

	case protocol.MethodToolsCall:
		if !registry.HasToolHandler() {
			return nil, methodNotFound("tools not supported")
		}
		var toolReq protocol.CallToolRequest
		if err := json.Unmarshal(req.Params, &toolReq); err != nil {
			return nil, invalidParams("tool", err)
		}
		result, err := registry.GetToolHandler().CallTool(ctx, &toolReq)
		if err != nil {
			return toolFailure(err)
		}
		// content is a required array in a tool result. A client rejects
		// the null that a nil slice would be sent as.
		if result != nil && result.Content == nil {
			result.Content = []protocol.ToolContent{}
		}
		return result, nil

	case protocol.MethodResourcesList:
		if registry.HasResourceHandler() {
			return registry.GetResourceHandler().ListResources(ctx)
		}
		return &protocol.ListResourcesResponse{Resources: []protocol.Resource{}}, nil

	case protocol.MethodResourcesRead:
		if !registry.HasResourceHandler() {
			return nil, methodNotFound("resources not supported")
		}
		var resourceReq protocol.ReadResourceRequest
		if err := json.Unmarshal(req.Params, &resourceReq); err != nil {
			return nil, invalidParams("resource", err)
		}
		return registry.GetResourceHandler().ReadResource(ctx, &resourceReq)

	case protocol.MethodPromptsList:
		if registry.HasPromptHandler() {
			return registry.GetPromptHandler().ListPrompts(ctx)
		}
		return &protocol.ListPromptsResponse{Prompts: []protocol.Prompt{}}, nil

	case protocol.MethodPromptsGet:
		if !registry.HasPromptHandler() {
			return nil, methodNotFound("prompts not supported")
		}
		var promptReq protocol.GetPromptRequest
		if err := json.Unmarshal(req.Params, &promptReq); err != nil {
			return nil, invalidParams("prompt", err)
		}
		return registry.GetPromptHandler().GetPrompt(ctx, &promptReq)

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
func (ss *session) handleNotification(req *protocol.Request) {
	switch req.Method {
	case protocol.MethodInitialized, protocol.NotificationInitialized:
		log.Printf("Server initialized successfully")

	case protocol.NotificationCancelled:
		var params protocol.CancelledParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			log.Printf("Ignoring malformed notifications/cancelled: %v", err)
			return
		}
		if ss.tracker.cancel(params.RequestID) {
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
func (ss *session) handleInitialize(params json.RawMessage) (*protocol.InitializeResponse, error) {
	var initReq protocol.InitializeRequest
	if err := json.Unmarshal(params, &initReq); err != nil {
		return nil, invalidParams("initialization", err)
	}

	// Remember who the client is and what it can do: handlers can ask for
	// its name and version, and elicit refuses politely when the client
	// did not advertise the matching capability.
	ss.clientMu.Lock()
	ss.client = &initReq
	ss.clientMu.Unlock()

	options := ss.server.options
	registry := ss.server.registry

	capabilities := protocol.Capabilities{
		// Logging is always advertised: the server may or may not emit
		// notifications/message, but supporting logging/setLevel costs
		// nothing, so every server exposes the capability.
		Logging: &protocol.LoggingInfo{},
	}
	if registry.HasToolHandler() {
		// A connection without a transport (a single HTTP request) can not
		// be sent the notification, so it is not promised one.
		capabilities.Tools = &protocol.ToolsInfo{
			ListChanged: options.ToolsListChanged && ss.transport != nil,
		}
	}
	if registry.HasResourceHandler() {
		capabilities.Resources = &protocol.ResourcesInfo{}
	}
	if registry.HasPromptHandler() {
		capabilities.Prompts = &protocol.PromptsInfo{}
	}

	return &protocol.InitializeResponse{
		ProtocolVersion: protocol.NegotiateVersion(initReq.ProtocolVersion),
		ServerInfo: protocol.ServerInfo{
			Name:       options.Name,
			Title:      options.Title,
			Version:    options.Version,
			Icons:      options.Icons,
			WebsiteURL: options.WebsiteURL,
		},
		Capabilities: capabilities,
		Instructions: options.Instructions,
	}, nil
}

// clientInfo returns the name and version the client gave during initialize,
// or nil before initialize.
func (ss *session) clientInfo() *protocol.ClientInfo {
	ss.clientMu.RLock()
	defer ss.clientMu.RUnlock()
	if ss.client == nil {
		return nil
	}
	return &ss.client.ClientInfo
}

// sendNotification sends a server-initiated notification to the client.
func (ss *session) sendNotification(method string, params interface{}) error {
	notification, err := protocol.NewNotification(method, params)
	if err != nil {
		return fmt.Errorf("failed to build notification: %w", err)
	}
	return ss.transport.SendNotification(notification)
}

// logMessage emits a notifications/message if level is at or above the
// connection's current threshold.
func (ss *session) logMessage(level, loggerName string, data interface{}) error {
	msgRank := protocol.LogLevelRank(level)
	if msgRank < 0 {
		return nil
	}
	ss.logMu.RLock()
	threshold := ss.logLevel
	ss.logMu.RUnlock()
	if msgRank < protocol.LogLevelRank(threshold) {
		return nil
	}
	return ss.sendNotification(protocol.NotificationMessage, protocol.LogMessageParams{
		Level:  level,
		Logger: loggerName,
		Data:   data,
	})
}

// sendResponse sends a successful response
func (ss *session) sendResponse(id interface{}, result interface{}) {
	response := &protocol.Response{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}

	if ss.server.logPayloads {
		log.Printf("MCP server response:\n%v\n", truncatedJSON(response))
	}
	if err := ss.transport.Send(response); err != nil {
		log.Printf("Error sending response: %v", err)
	}
}

// sendError sends an error response
func (ss *session) sendError(id interface{}, rpcErr *protocol.Error) {
	response := &protocol.Response{
		JSONRPC: "2.0",
		ID:      id,
		Error:   rpcErr,
	}

	if ss.server.logPayloads {
		log.Printf("MCP server error response:\n%v\n", truncatedJSON(response))
	}
	if err := ss.transport.Send(response); err != nil {
		log.Printf("Error sending error response: %v", err)
	}
}
