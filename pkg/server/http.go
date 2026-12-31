package server

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/gomcpgo/mcp/pkg/protocol"
)

// HTTPHandler returns the server as an http.Handler, so that it can be a
// service many clients reach over the network. It speaks the Streamable HTTP
// transport of the MCP specification in its simple form: one POST per
// message, answered with plain JSON.
//
// Mount it on a path of your own http.Server, with your own TLS and your own
// check of the caller in front of it. The context a handler gets is derived
// from the context of the HTTP request, so a value that your check puts
// there (the tenant, say) reaches CallTool, and a client that goes away
// cancels the call.
//
// There is no session and no stream from the server. Each request stands
// alone, so progress, log notifications and elicitation are not available,
// and handler.ClientInfoFromContext returns the zero value.
//
// A request body of more than 4 MB is refused with 413.
//
// A request that carries an Origin header is refused, which is the defence
// against DNS rebinding the specification asks for: MCP clients are not web
// pages and send none. To serve a web page, check the Origin yourself and
// remove the header before the request gets here.
func (s *Server) HTTPHandler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

// maxHTTPBody is the largest request body the HTTP handler reads.
const maxHTTPBody = 4 << 20

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// GET would open a stream from the server and DELETE would end a
	// session. This handler has neither, and the answer for that is 405.
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "this endpoint takes POST only", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" {
		writeHTTPError(w, http.StatusForbidden, protocol.InvalidRequest, "requests with an Origin header are not accepted")
		return
	}
	if version := r.Header.Get("MCP-Protocol-Version"); version != "" && !supportedVersion(version) {
		writeHTTPError(w, http.StatusBadRequest, protocol.InvalidRequest, "unsupported MCP-Protocol-Version: "+version)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHTTPBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeHTTPError(w, http.StatusRequestEntityTooLarge, protocol.InvalidRequest, "the request body is larger than 4 MB")
			return
		}
		writeHTTPError(w, http.StatusBadRequest, protocol.ParseError, "could not read the request body: "+err.Error())
		return
	}
	var msg struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      interface{}     `json:"id"`
		Method  *string         `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		code := protocol.ParseError
		if json.Valid(body) {
			// Valid JSON of the wrong shape, for example a batch array.
			code = protocol.InvalidRequest
		}
		writeHTTPError(w, http.StatusBadRequest, code, "the body is not a JSON-RPC message: "+err.Error())
		return
	}
	if msg.JSONRPC != "2.0" {
		writeHTTPError(w, http.StatusBadRequest, protocol.InvalidRequest, "the body is not a JSON-RPC 2.0 message")
		return
	}

	// A notification, or a response to a request of the server. Without a
	// session there is nothing either could act on, so it is only accepted.
	if msg.Method == nil || msg.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	req := &protocol.Request{JSONRPC: "2.0", ID: msg.ID, Method: *msg.Method, Params: msg.Params}
	if s.logPayloads {
		log.Printf("MCP server req received:\n%v\n", truncatedJSON(req))
	}
	start := time.Now()

	// A session for this one request: it has no transport, so the answer is
	// all that can be sent.
	ss := &session{server: s}
	result, rpcErr := ss.answer(r.Context(), req)

	response := &protocol.Response{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcErr}
	if s.logPayloads {
		log.Printf("MCP server response:\n%v\n", truncatedJSON(response))
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("Error sending response: %v", err)
	}
	status, size := answerStatus(result, rpcErr)
	logRequest(req, start, status, size)
}

// writeHTTPError refuses a message that was not accepted: an HTTP error
// status, with a JSON-RPC error that has no id as the body.
func writeHTTPError(w http.ResponseWriter, status, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(&protocol.Response{
		JSONRPC: "2.0",
		Error:   &protocol.Error{Code: code, Message: message},
	})
}

func supportedVersion(version string) bool {
	for _, v := range protocol.SupportedVersions {
		if v == version {
			return true
		}
	}
	return false
}
