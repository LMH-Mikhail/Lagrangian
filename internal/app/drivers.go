// Package app wires concrete L2 component drivers into the global component
// registries. Entrypoint binaries (lagrangian-server, lagrangian-mcp) and
// integration tests import this package for side effects so L1 internal/core
// remains decoupled from concrete vendor adapters.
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
