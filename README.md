# Go MCP Framework

A Go framework for building Model Context Protocol (MCP) servers that enable Large Language Models (LLMs) to securely access tools and data sources.

## Installation

```bash
go get github.com/gomcpgo/mcp
```

## Quick Start

Here's a minimal example of creating an MCP server:

```go
package main

import (
    "context"
    "encoding/json"
    "log"

    "github.com/gomcpgo/mcp/pkg/handler"
    "github.com/gomcpgo/mcp/pkg/server"
    "github.com/gomcpgo/mcp/pkg/protocol"
)

func main() {
    // Create handler registry
    registry := handler.NewHandlerRegistry()

    // Register your tool handler
    registry.RegisterToolHandler(&MyToolHandler{})

    // Create and start server
    srv := server.New(server.Options{
        Name:     "my-server",
        Version:  "1.0.0",
        Registry: registry,
    })

    if err := srv.Run(); err != nil {
        log.Fatal(err)
    }
}

// MyToolHandler implements the ToolHandler interface
type MyToolHandler struct{}

func (h *MyToolHandler) ListTools(ctx context.Context) (*protocol.ListToolsResponse, error) {
    return &protocol.ListToolsResponse{
        Tools: []protocol.Tool{
            {
                Name:        "my-tool",
                Description: "Description of my tool",
                InputSchema: json.RawMessage(`{
                    "type": "object",
                    "properties": {
                        "param1": {
                            "type": "string",
                            "description": "Description of param1"
                        }
                    },
                    "required": ["param1"]
                }`),
            },
        },
    }, nil
}

func (h *MyToolHandler) CallTool(ctx context.Context, req *protocol.CallToolRequest) (*protocol.CallToolResponse, error) {
    // Handle tool execution
    result := "Tool execution result"
    
    return &protocol.CallToolResponse{
        Content: []protocol.ToolContent{
            {
                Type: "text",
                Text: result,
            },
        },
    }, nil
}
```

## Handler Types

The framework supports three types of handlers:

### 1. Tool Handler

For implementing tools that LLMs can execute:

```go
type ToolHandler interface {
    ListTools(ctx context.Context) (*ListToolsResponse, error)
    CallTool(ctx context.Context, req *CallToolRequest) (*CallToolResponse, error)
}
```

### 2. Resource Handler

For exposing data that LLMs can read:

```go
type ResourceHandler interface {
    ListResources(ctx context.Context) (*ListResourcesResponse, error)
    ReadResource(ctx context.Context, req *ReadResourceRequest) (*ReadResourceResponse, error)
}
```

### 3. Prompt Handler

For providing prompt templates:

```go
type PromptHandler interface {
    ListPrompts(ctx context.Context) (*ListPromptsResponse, error)
    GetPrompt(ctx context.Context, req *GetPromptRequest) (*GetPromptResponse, error)
}
```

## Typed Tools

Writing the list of tools in one place, the schemas by hand and a switch over the names in another place lets them drift apart. With typed tools each tool is registered in one call: its definition, a struct for its arguments and the function that runs it.

```go
type SearchArgs struct {
    Query string `json:"query" description:"What to search for"`
    Limit int    `json:"limit,omitempty" description:"Maximum number of results"`
    Sort  string `json:"sort,omitempty" enum:"new,top"`
}

tools := handler.NewTools()
handler.AddTool(tools, protocol.Tool{Name: "search", Description: "Searches the index"},
    func(ctx context.Context, args SearchArgs) (*protocol.CallToolResponse, error) {
        // args is already checked and decoded
        return &protocol.CallToolResponse{
            Content: []protocol.ToolContent{{Type: "text", Text: "results for " + args.Query}},
        }, nil
    })

registry := handler.NewHandlerRegistry()
registry.RegisterToolHandler(tools)
```

The input schema is derived from the struct:

- The name of an argument is the name in the `json` tag.
- An argument is required unless its `json` tag has `omitempty` or the field is a pointer.
- The `description` tag is the description of the argument.
- The `enum` tag lists the values a string argument can have, separated by commas.
- Nested structs, slices and maps with string keys are supported. Embedded fields, a type that contains itself and the `string` option of the `json` tag are not: `AddTool` panics at startup with a message that names the type.
- An integer argument must be between -(2^53 - 1) and 2^53 - 1. JSON does not carry a larger one exactly, so it is refused and not rounded. Take a larger number as a string.

When the tool is called, the arguments are checked against that schema and decoded into the struct. Arguments that do not fit are not passed to your function. The model gets an error that names the argument, for example `argument "limit" must be an integer, got a string`, and can correct the call.

## Errors

There are two kinds of errors, and the framework sends them differently.

- **The tool failed** (an API said no, a file is missing, an argument is out of range). Return a plain Go error from `CallTool`, or a result with `IsError: true`. The client gets a normal tool result with `isError` set and your message as its text, so the model can read it and react.
- **The request itself is wrong** (an unknown tool). Return a `*protocol.Error` with a JSON-RPC code. It is sent as a JSON-RPC error with that code.

```go
func (h *MyToolHandler) CallTool(ctx context.Context, req *protocol.CallToolRequest) (*protocol.CallToolResponse, error) {
    switch req.Name {
    case "read_file":
        content, err := os.ReadFile(path)
        if err != nil {
            return nil, fmt.Errorf("could not read %s: %w", path, err) // tool result with isError
        }
        // ...
    default:
        return nil, &protocol.Error{Code: protocol.InvalidParams, Message: "Unknown tool: " + req.Name}
    }
}
```

The framework itself answers an unknown method with `-32601` and params that do not parse with `-32602`. A panic in a handler is answered with `-32603`, and the server keeps running.

## Instructions

A server can send a text that the client gives to the model before any tool is called. Use it for rules that apply to all tools.

```go
srv := server.New(server.Options{
    Name:         "my-server",
    Version:      "1.0.0",
    Registry:     registry,
    Instructions: "Call list_projects first. All paths are relative to the project root.",
})
```

## Who Is Calling

A handler can read the name and version the client gave during `initialize`:

```go
client := handler.ClientInfoFromContext(ctx) // client.Name, client.Version
```

## Serving over HTTP

`Run` serves one client over standard input and output. To be a service that many clients reach over the network, mount the server on your own `http.Server`:

```go
srv := server.New(server.Options{Name: "my-server", Version: "1.0.0", Registry: registry})

mux := http.NewServeMux()
mux.Handle("/mcp", checkToken(srv.HTTPHandler()))
log.Fatal(http.ListenAndServeTLS(":8443", certFile, keyFile, mux))
```

This is the Streamable HTTP transport of the MCP specification in its simple form: one POST per message, answered with plain JSON.

- TLS and the check of the caller are yours. The handler does neither.
- The context a tool handler gets is derived from the context of the HTTP request. A value that your own check puts there, the tenant for example, reaches `CallTool`. A client that goes away cancels the call.
- There is no session and no stream from the server. Progress, log notifications and elicitation are not available over HTTP, and `handler.ClientInfoFromContext` returns the zero value.
- A request body of more than 4 MB is refused with 413.
- A request with an `Origin` header is refused with 403. This is the defence against DNS rebinding that the specification asks for, and MCP clients are not web pages and send no `Origin`. To serve a web page, check the `Origin` in your own middleware and remove the header before the request reaches the handler.

## Tools That Change

If the list of tools can change while the server runs, declare it and tell the client when it happens:

```go
srv := server.New(server.Options{Name: "my-server", Registry: registry, ToolsListChanged: true})

// later, when the list has changed
srv.SendNotification(protocol.NotificationToolsListChanged, nil)
```

This works over standard input and output. Over HTTP the server can not send notifications, so the capability is not declared there.

## Logging

The log goes to standard error and has one line per request: the method, the name of the tool, whether it failed, the duration and the sizes. Arguments and results are not logged, because they can hold file contents and secrets.

```
MCP tools/call search: ok in 132ms, 45 bytes in, 2048 bytes out
```

After the colon comes `ok`, `tool error` (a result with `isError`), `error` with the JSON-RPC code, or `cancelled` for a call that the client cancelled and that got no answer.

To see every request and answer in full while you debug, set the environment variable `MCP_LOG_PAYLOADS=1`.

## Complete Example

Here's a more complete example showing all handler types:

```go
package main

import (
    "context"
    "encoding/json"
    "log"

    "github.com/gomcpgo/mcp/pkg/handler"
    "github.com/gomcpgo/mcp/pkg/server"
    "github.com/gomcpgo/mcp/pkg/protocol"
)

type MyServer struct {
    handler.ToolHandler
    handler.ResourceHandler
    handler.PromptHandler
}

func (s *MyServer) ListTools(ctx context.Context) (*protocol.ListToolsResponse, error) {
    return &protocol.ListToolsResponse{
        Tools: []protocol.Tool{
            {
                Name:        "my-tool",
                Description: "Description of my tool",
                InputSchema: json.RawMessage(`{
                    "type": "object",
                    "properties": {
                        "param1": {"type": "string"}
                    }
                }`),
            },
        },
    }, nil
}

func (s *MyServer) CallTool(ctx context.Context, req *protocol.CallToolRequest) (*protocol.CallToolResponse, error) {
    return &protocol.CallToolResponse{
        Content: []protocol.ToolContent{
            {
                Type: "text",
                Text: "Tool result",
            },
        },
    }, nil
}

func (s *MyServer) ListResources(ctx context.Context) (*protocol.ListResourcesResponse, error) {
    return &protocol.ListResourcesResponse{
        Resources: []protocol.Resource{
            {
                URI:         "file:///example.txt",
                Name:        "Example File",
                Description: "An example resource",
                MimeType:    "text/plain",
            },
        },
    }, nil
}

func (s *MyServer) ReadResource(ctx context.Context, req *protocol.ReadResourceRequest) (*protocol.ReadResourceResponse, error) {
    return &protocol.ReadResourceResponse{
        Contents: []protocol.ResourceContent{
            {
                URI:      req.URI,
                Text:     "Resource content",
                MimeType: "text/plain",
            },
        },
    }, nil
}

func (s *MyServer) ListPrompts(ctx context.Context) (*protocol.ListPromptsResponse, error) {
    return &protocol.ListPromptsResponse{
        Prompts: []protocol.Prompt{
            {
                Name:        "my-prompt",
                Description: "A prompt template",
                Arguments: []protocol.PromptArgument{
                    {
                        Name:        "arg1",
                        Description: "First argument",
                        Required:    true,
                    },
                },
            },
        },
    }, nil
}

func (s *MyServer) GetPrompt(ctx context.Context, req *protocol.GetPromptRequest) (*protocol.GetPromptResponse, error) {
    return &protocol.GetPromptResponse{
        Messages: []protocol.Message{
            {
                Role: "user",
                Content: protocol.MessageContent{
                    Type: "text",
                    Text: "Prompt content",
                },
            },
        },
    }, nil
}

func main() {
    myServer := &MyServer{}
    registry := handler.NewHandlerRegistry()
    
    registry.RegisterToolHandler(myServer)
    registry.RegisterResourceHandler(myServer)
    registry.RegisterPromptHandler(myServer)

    srv := server.New(server.Options{
        Name:     "complete-server",
        Version:  "1.0.0",
        Registry: registry,
    })

    if err := srv.Run(); err != nil {
        log.Fatal(err)
    }
}
```

## Using with Claude Desktop

To use your MCP server with Claude Desktop, add it to `claude_desktop_config.json`:

```json
{
    "mcpServers": {
        "my-server": {
            "command": "path/to/your/server",
            "args": ["arg1", "arg2"]
        }
    }
}
```

Location of config file:
- MacOS: `~/Library/Application Support/Claude/claude_desktop_config.json`
- Windows: `%APPDATA%\Claude\claude_desktop_config.json`

## Testing

The package `mcptest` runs your server in memory and talks to it the way a client does, so a test covers the whole path over the protocol: the handshake, the list of tools, a call and its errors.

```go
func TestMyServer(t *testing.T) {
    registry := handler.NewHandlerRegistry()
    registry.RegisterToolHandler(&MyToolHandler{})

    client := mcptest.NewClient(t, server.Options{Name: "my-server", Version: "1.0.0", Registry: registry})

    if _, err := client.Initialize(); err != nil {
        t.Fatalf("Initialize failed: %v", err)
    }

    tools, err := client.ListTools()
    if err != nil || len(tools) != 1 {
        t.Fatalf("ListTools = %v, %v", tools, err)
    }

    result, err := client.CallTool("my-tool", map[string]interface{}{"param1": "test"})
    if err != nil {
        t.Fatalf("CallTool failed: %v", err) // a protocol error, as a *protocol.Error
    }
    if result.IsError {
        t.Fatalf("the tool failed: %s", result.Content[0].Text)
    }
}
```

The server is stopped when the test ends. `client.Call(method, params)` sends any other request and returns the raw result.

A server can also be driven from a shell pipe. The answers are written before the server exits, also when the input ends right after the requests:

```bash
echo '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | ./my-server
```

After the input has ended, `Run` waits at most 2 seconds for calls that are still running, and then returns without their answers. It does not wait for a call that the client has cancelled. A call that waits for an answer to `Elicit` gets an error at once.

## Best Practices

1. **Error Handling**
   - Use appropriate error types
   - Provide meaningful error messages
   - Handle all error cases

2. **Configuration**
   - Use environment variables for sensitive data
   - Make file paths configurable
   - Validate all configuration

3. **Security**
   - Validate all inputs
   - Limit file system access
   - Use proper permissions

4. **Testing**
   - Write unit tests
   - Test edge cases
   - Test the whole server over the protocol with `mcptest`

## Learn More

- [MCP Specification](https://modelcontextprotocol.io/)
- [MCP Server Development Guide](MCP_SERVER_DEVELOPMENT_GUIDE.md)
