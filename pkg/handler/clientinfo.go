package handler

import (
	"context"

	"github.com/gomcpgo/mcp/pkg/protocol"
)

type clientInfoKey struct{}

// WithClientInfo returns ctx with the client's name and version attached.
// The MCP server dispatcher uses this; callers outside the framework should
// not need it.
func WithClientInfo(ctx context.Context, info protocol.ClientInfo) context.Context {
	return context.WithValue(ctx, clientInfoKey{}, info)
}

// ClientInfoFromContext returns the name and version the client gave during
// initialize. It returns the zero value when they are not known: the client
// did not initialize, or the transport keeps no state between requests.
func ClientInfoFromContext(ctx context.Context) protocol.ClientInfo {
	info, _ := ctx.Value(clientInfoKey{}).(protocol.ClientInfo)
	return info
}
