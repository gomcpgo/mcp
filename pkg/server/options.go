package server

import (
	"github.com/gomcpgo/mcp/pkg/handler"
	"github.com/gomcpgo/mcp/pkg/protocol"
	"github.com/gomcpgo/mcp/pkg/transport"
)

// Options configures the MCP server. Title, Icons, and WebsiteURL feed the
// MCP 2025-11-25 Implementation fields the server advertises during
// initialize; leaving them zero-valued keeps them out of the response.
type Options struct {
	Name       string
	Title      string
	Version    string
	Icons      []protocol.Icon
	WebsiteURL string
	// Instructions is sent in the answer to initialize. The client can give
	// it to the model before any tool is called.
	Instructions string
	// ToolsListChanged tells the client that the list of tools can change
	// while the server runs. Set it when the server sends
	// protocol.NotificationToolsListChanged with SendNotification.
	ToolsListChanged bool
	Registry         *handler.HandlerRegistry
	Transport        transport.Transport
}

// DefaultOptions returns the default server options
func DefaultOptions() Options {
	return Options{
		Name:      "mcp-server",
		Version:   "1.0.0",
		Transport: transport.NewStdioTransport(),
		Registry:  handler.NewHandlerRegistry(),
	}
}
