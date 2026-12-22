// Command lagrangian-mcp 将 Lagrangian 暴露为标准 stdio MCP Server，供本地 AI 客户端
// （Codex、Antigravity、Cursor、Claude Desktop 及各类 IDE）无缝接入。
// 支持两种运行模式：
//  1. 远端桥接模式（指定 --server / LAGRANGIAN_SERVER）：将 stdio JSON-RPC 请求转发至远端 lagrangian-server 的 /mcp 端点；
//  2. 本机直连模式（未指定 --server）：直接打开本机配置、加密凭据库与 SQLite 提供离线 stdio MCP 服务。
// 注意：所有运行日志强制输出至 os.Stderr，严禁污染承载 JSON-RPC 协议帧的 os.Stdout。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	_ "github.com/lagrangian-dev/lagrangian/internal/app"
	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/platform/paths"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
	"github.com/lagrangian-dev/lagrangian/internal/transport/mcp"
	"github.com/lagrangian-dev/lagrangian/internal/version"
)

func main() {
	log.SetOutput(os.Stderr)

	var (
		serverURL   = flag.String("server", os.Getenv("LAGRANGIAN_SERVER"), "远端 Lagrangian 服务端地址（设置后以跨机 stdio 桥接模式运行）")
		token       = flag.String("token", os.Getenv("LAGRANGIAN_TOKEN"), "远端服务端 Bearer Token")
		homeDir     = flag.String("home", "", "本机直连模式下的 Lagrangian 主目录")
		configFile  = flag.String("config", "", "本机直连模式下的配置文件路径")
		showVersion = flag.Bool("version", false, "打印版本信息并退出")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String("lagrangian-mcp"))
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if strings.TrimSpace(*serverURL) != "" {
		if err := mcp.ServeStdioProxy(ctx, *serverURL, *token, os.Stdin, os.Stdout); err != nil {
			log.Fatalf("lagrangian-mcp bridge 退出: %v", err)
		}
		return
	}

	layout, err := paths.Resolve(*homeDir)
	if err != nil {
		log.Fatalf("解析路径失败: %v", err)
	}
	cfgPath := layout.ConfigFile
	if strings.TrimSpace(*configFile) != "" {
		cfgPath = *configFile
	}
	secretStore, err := secrets.Open(layout.SecretsDir)
	if err != nil {
		log.Fatalf("初始化凭据存储失败: %v", err)
	}
	svc, err := core.NewService(layout, cfgPath, secretStore)
	if err != nil {
		log.Fatalf("加载 Lagrangian 服务失败: %v", err)
	}
	defer svc.Close()

	if !svc.IsInitialized() {
		log.Fatalf("Lagrangian 尚未初始化，请先运行 lagrangian-server init")
	}

	gw := mcp.NewGateway(svc)
	if err := gw.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil {
		log.Fatalf("lagrangian-mcp stdio 退出: %v", err)
	}
}
