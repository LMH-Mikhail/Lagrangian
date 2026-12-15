package core

import (
	// Register built-in L2 CodeHost, IssueTracker, and AgentSource drivers via init().
	_ "github.com/lagrangian-dev/lagrangian/internal/components/agentsource/antigravity"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/agentsource/codex"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/codehost/github"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/codehost/gitlab"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/issuetracker/jira"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/orchestrator/multica"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/wiki/confluence"
)
