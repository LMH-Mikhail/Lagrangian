// Package app 通过空导入（blank import）将所有具体 L2 外部组件驱动注册到全局组件注册表。
// 入口二进制（lagrangian-server、lagrangian-mcp）及集成测试统一引入本包，
// 以保持 L1 平台内核（internal/core）与各具体第三方厂商适配器完全解耦。
package app

import (
	_ "github.com/lagrangian-dev/lagrangian/internal/components/agentsource/antigravity"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/agentsource/codex"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/codehost/github"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/codehost/gitlab"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/issuetracker/jira"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/orchestrator/multica"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/wiki/confluence"
)
