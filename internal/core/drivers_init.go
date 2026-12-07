package core

import (
	// Register built-in L2 CodeHost and IssueTracker drivers via init().
	_ "github.com/lagrangian-dev/lagrangian/internal/components/codehost/github"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/codehost/gitlab"
	_ "github.com/lagrangian-dev/lagrangian/internal/components/issuetracker/jira"
)
