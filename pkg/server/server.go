package server

import (
	"os"

	"github.com/gomcpgo/mcp/pkg/handler"
)

// Server represents an MCP server instance. It holds what is the same for
// every client. The state of one connection is in session.
type Server struct {
	options  Options
	registry *handler.HandlerRegistry

	// conn is the connection over the transport of the options, which is
	// standard input and output unless another one was given. Run serves it.
	conn *session

	// logPayloads writes every request and answer to the log in full. It is
	// off unless the environment variable MCP_LOG_PAYLOADS is 1, because the
	// messages can hold file contents and secrets. Without it the log has
	// one line per request.
	logPayloads bool
}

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
	defaultOpts.ToolsListChanged = options.ToolsListChanged
	if options.Registry != nil {
		defaultOpts.Registry = options.Registry
	}
	if options.Transport != nil {
		defaultOpts.Transport = options.Transport
	}

	s := &Server{
		options:     defaultOpts,
		registry:    defaultOpts.Registry,
		logPayloads: os.Getenv("MCP_LOG_PAYLOADS") == "1",
	}
	s.conn = newSession(s, defaultOpts.Transport)
	return s
}

// Run starts the server and handles requests until the input ends.
func (s *Server) Run() error {
	return s.conn.run()
}

// SendNotification sends a server-initiated notification to the client.
// Used for events like notifications/tools/list_changed, notifications/progress,
// notifications/message (logging), etc.
func (s *Server) SendNotification(method string, params interface{}) error {
	return s.conn.sendNotification(method, params)
}

// LogMessage emits a notifications/message if level is at or above the
// server's current threshold (controlled by logging/setLevel, default
// "info"). Unknown levels are silently dropped. loggerName is optional.
func (s *Server) LogMessage(level, loggerName string, data interface{}) error {
	return s.conn.logMessage(level, loggerName, data)
}
