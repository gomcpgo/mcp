package server

import (
	"testing"

	"github.com/gomcpgo/mcp/pkg/handler"
)

func TestServerOptions(t *testing.T) {
	// Test default options
	defaults := DefaultOptions()
	if defaults.Name != "mcp-server" {
		t.Errorf("default Name = %v, want %v", defaults.Name, "mcp-server")
	}
	if defaults.Version != "1.0.0" {
		t.Errorf("default Version = %v, want %v", defaults.Version, "1.0.0")
	}
	if defaults.Registry == nil {
		t.Error("default Registry is nil")
	}
	if defaults.Transport == nil {
		t.Error("default Transport is nil")
	}
}

func TestServerOptionsValidation(t *testing.T) {
	// Test server creation with nil options
	server := New(Options{})
	if server.options.Name == "" {
		t.Error("server should have default name when none provided")
	}
	if server.options.Version == "" {
		t.Error("server should have default version when none provided")
	}
	if server.registry == nil {
		t.Error("server should have default registry when none provided")
	}
	if server.conn.transport == nil {
		t.Error("server should have default transport when none provided")
	}

	// Test server creation with partial options
	customRegistry := handler.NewHandlerRegistry()
	server = New(Options{
		Name:     "partial-test",
		Registry: customRegistry,
	})

	if server.options.Name != "partial-test" {
		t.Error("server should use provided name")
	}
	if server.options.Version == "" {
		t.Error("server should have default version when none provided")
	}
	if server.registry != customRegistry {
		t.Error("server should use provided registry")
	}
	if server.conn.transport == nil {
		t.Error("server should have default transport when none provided")
	}
}
