// Command daedalus-smoke is the build smoke verifier for the Daedalus Go workspace.
//
// Its sole purpose is to really compile and execute the workspace's two key
// dependencies under the current toolchain:
//  1. github.com/modelcontextprotocol/go-sdk v1.7.0 -- construct an MCP server,
//     register a demo tool, and complete a real initialize + tools/call round
//     trip over an in-memory transport;
//  2. github.com/BurntSushi/toml -- decode an embedded TOML config to prove the
//     config-parsing capability required by policy.toml is available.
//
// This program contains no product logic; real servers/audit and the like are
// out of scope here.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Daedalusys/daedalus-core/internal/version"
	sdkversion "github.com/Daedalusys/daedalus-sdk/version"
)

// smokeConfig is the TOML schema for the smoke test: proves BurntSushi/toml can
// parse the key-value configuration shapes needed by policy.toml.
type smokeConfig struct {
	Name     string `toml:"name"`
	ReadOnly bool   `toml:"read_only"`
}

// embeddedTOML is the embedded sample config: legal TOML carried in one Go string
// (TOML requires one key-value pair per line, so escaped newlines encode two entries).
const embeddedTOML = "name = \"daedalus-smoke\"\nread_only = true\n"

// pingIn / pingOut are the input and output JSON Schema carrier types for the demo tool.
type (
	pingIn struct {
		Message string `json:"message"`
	}
	pingOut struct {
		Echo string `json:"echo"`
	}
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "smoke FAILED: %v\n", err)
		os.Exit(1)
	}
}

// run executes the smoke flow in order: parse config -> register tool -> in-memory
// round trip -> verify reply; any step failure is returned as an error and main
// turns it into a non-zero exit code.
func run() error {
	// Step 1: BurntSushi/toml parsing.
	var cfg smokeConfig
	if _, err := toml.Decode(embeddedTOML, &cfg); err != nil {
		return fmt.Errorf("解析内嵌 TOML 失败: %w", err)
	}
	fmt.Printf("toml : name=%s read_only=%v\n", cfg.Name, cfg.ReadOnly)

	// Step 2: construct the MCP server with go-sdk and register the demo tool.
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "daedalus-smoke",
		Version: sdkversion.Version,
	}, nil)

	// In v1.7.0 ToolAnnotations.DestructiveHint is *bool and the SDK exports no
	// address helper, so take the address of an explicit local variable (a read-only
	// tool is necessarily non-destructive).
	nonDestructive := false
	mcp.AddTool(server, &mcp.Tool{
		Name:        "smoke_ping",
		Description: "冒烟测试工具:回显输入消息,验证 go-sdk 与工具注册链路可用",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Smoke Ping",
			ReadOnlyHint:    true,
			DestructiveHint: &nonDestructive,
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in pingIn) (*mcp.CallToolResult, pingOut, error) {
		echo := "pong: " + in.Message
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: echo}},
		}, pingOut{Echo: echo}, nil
	})

	// Step 3: real in-memory client round trip (initialize + tools/call).
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// One call creates paired client/server transports backed by net.Pipe, with zero network dependency.
	clientTransport, serverTransport := mcp.NewInMemoryTransports()

	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Run(ctx, serverTransport) }()

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "daedalus-smoke-client",
		Version: sdkversion.Version,
	}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		return fmt.Errorf("MCP 客户端握手失败: %w", err)
	}

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "smoke_ping",
		Arguments: pingIn{Message: cfg.Name},
	})
	if err != nil {
		return fmt.Errorf("tools/call 调用失败: %w", err)
	}
	if res.IsError {
		return fmt.Errorf("tools/call 返回错误结果: %+v", res.Content)
	}
	if len(res.Content) != 1 {
		return fmt.Errorf("tools/call 回包内容块数量异常: got %d, want 1", len(res.Content))
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return fmt.Errorf("tools/call 回包不是文本内容: %T", res.Content[0])
	}
	if want := "pong: " + cfg.Name; text.Text != want {
		return fmt.Errorf("tools/call 回显不符: got %q, want %q", text.Text, want)
	}
	fmt.Printf("mcp  : tool=smoke_ping echo=%q (server %s v%s)\n", text.Text, version.ModulePath, sdkversion.Version)

	// Step 4: deterministic shutdown (close the session -> server exits as the connection closes).
	if err := session.Close(); err != nil {
		return fmt.Errorf("关闭 MCP 客户端会话失败: %w", err)
	}
	if err := <-serverDone; err != nil {
		return fmt.Errorf("MCP 服务器退出异常: %w", err)
	}

	fmt.Println("SMOKE OK")
	return nil
}

// headless trigger 045901
