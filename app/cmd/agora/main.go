// 单二进制可执行入口与唯一组合根。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/mobile"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
	"github.com/phantom5099/AgentAgora/app/edge/cli"
	"github.com/phantom5099/AgentAgora/app/edge/httpapi"
	"github.com/phantom5099/AgentAgora/app/edge/mcp"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
	"github.com/phantom5099/AgentAgora/web"
)

func main() {
	if err := runMain(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

// runMain 绑定进程级中断信号并在函数返回前可靠释放信号监听，将命令行参数交由 dispatch 分发。
func runMain(args []string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return dispatch(ctx, args)
}

// dispatch 在进程入口层直接承接 serve 与 mcp 两种服务端运行模式，其余用户子命令交由 app/edge/cli 处理。
func dispatch(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			return runServe(ctx, args[1:])
		case "mcp":
			return runMCP(ctx, args[1:])
		}
	}
	return cli.RunContext(ctx, args, cli.Hooks{})
}

// runServe 解析守护进程启动参数，装配存储、外部驱动、房间、移动端鉴权、MCP 与 HTTP/SSE 服务并阻塞运行。
func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	hostFlag := fs.String("host", paths.DefaultHost, "Bind address (loopback recommended)")
	portFlag := fs.Int("port", paths.DefaultPort, "Port to listen on")
	mobileListenFlag := fs.String("mobile-listen", strings.TrimSpace(os.Getenv("AGENTAGORA_MOBILE_LISTEN")), "Optional dedicated mobile auth listener (e.g. 127.0.0.1:4319 or 0.0.0.0:4319)")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *portFlag < 0 || *portFlag > 65535 {
		return fmt.Errorf("invalid port %d (expected 0..65535)", *portFlag)
	}
	var mobileListen mobile.ListenAddr
	if rawMobile := strings.TrimSpace(*mobileListenFlag); rawMobile != "" {
		parsed, err := mobile.ParseListenAddr(rawMobile)
		if err != nil {
			return err
		}
		mobileListen = parsed
	}
	dataDir, err := paths.ResolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}

	st, err := sqlite.Open(ctx, paths.DBFile(dataDir))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	harnessSvc := harness.NewService(ctx, dataDir)
	defer harnessSvc.Close()

	roomSvc := room.NewService(ctx, st, harnessSvc)
	defer roomSvc.Shutdown()

	mobileSvc, err := mobile.NewService(dataDir)
	if err != nil {
		return err
	}

	mcpInst := mcp.New(roomSvc)
	srv := httpapi.NewServer(roomSvc, harnessSvc, mobileSvc, httpapi.Options{
		DataDir:      dataDir,
		Host:         strings.TrimSpace(*hostFlag),
		Port:         *portFlag,
		MobileListen: mobileListen,
		MCPHandler:   mcpInst.HTTPHandler(),
		UIFS:         web.DistFS(),
	})
	return srv.ListenAndServe(ctx)
}

// runMCP 解析 stdio MCP 模式启动参数，建立守护连接并运行 stdio MCP 协议主循环。
func runMCP(ctx context.Context, args []string) error {
	client, err := connectMCPClient(ctx, args)
	if err != nil {
		return err
	}
	return mcp.New(client).RunStdio(ctx)
}

// connectMCPClient 解析 mcp 模式参数并通过 httpapi.EnsureDaemon 获取已就绪的本地守护客户端。
func connectMCPClient(ctx context.Context, args []string) (*httpapi.Client, error) {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	portFlag := fs.Int("port", paths.DefaultPort, "Default daemon port if auto-starting")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if *portFlag < 0 || *portFlag > 65535 {
		return nil, fmt.Errorf("invalid port %d (expected 0..65535)", *portFlag)
	}
	dataDir, err := paths.ResolveDataDir(*dataDirFlag)
	if err != nil {
		return nil, err
	}
	return httpapi.EnsureDaemon(ctx, dataDir, strings.TrimSpace(*urlFlag), *portFlag)
}
