package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/platform/paths"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
)

func setupAutoLinkTestService(t *testing.T) *Service {
	t.Helper()
	home := t.TempDir()
	layout, err := paths.Resolve(home)
	if err != nil {
		t.Fatalf("paths.Resolve: %v", err)
	}
	secStore, err := secrets.Open(layout.SecretsDir)
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	svc, err := NewService(layout, layout.ConfigFile, secStore)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	if _, err := svc.InitSetup(SetupInitInput{
		Mode:    "standalone",
		Host:    "127.0.0.1",
		Port:    19000,
		DataDir: layout.DataDir,
	}); err != nil {
		t.Fatalf("InitSetup: %v", err)
	}
	return svc
}

func TestAutoLinkGuards(t *testing.T) {
	for _, k := range []string{"PROJ-000", "APP-000", "TEAM-000", "SYS-000", "PROJ-0", ""} {
		if !isPlaceholderIssueKey(k) {
			t.Fatalf("expected %q treated as placeholder issue key", k)
		}
	}
	for _, k := range []string{"PROJ-1536", "APP-1", "SYS-380"} {
		if isPlaceholderIssueKey(k) {
			t.Fatalf("expected %q treated as real issue key", k)
		}
	}
	for _, br := range []string{"main", "master", "develop", "dev", "release-5.3.0", "release/5.3"} {
		if !isPublicOrBaseBranch(br, "master") {
			t.Fatalf("expected %q filtered as universal public/base branch", br)
		}
	}
	for _, br := range []string{"feat/APP-000-database-details", "fix/PROJ-101-bug", "codex/APP-000-contract", "r-101-review"} {
		if isPublicOrBaseBranch(br, "master") {
			t.Fatalf("expected %q recognized as feature branch under neutral defaults", br)
		}
	}
	// Custom L3 BaseBranchPatterns cleanly filter team-specific naming conventions
	extra := []string{"r-*", "*-master", "*-dev", "hotfix-base"}
	for _, br := range []string{"r-5.2.0-dev", "prod-master", "feature-dev", "hotfix-base"} {
		if !isPublicOrBaseBranch(br, "master", extra...) {
			t.Fatalf("expected %q filtered when custom base_branch_patterns configured", br)
		}
	}
	if !branchContainsIssueKey("fix/PROJ-15-timeout", "PROJ-15") {
		t.Fatalf("expected exact boundary match")
	}
	if branchContainsIssueKey("fix/PROJ-153-timeout", "PROJ-15") {
		t.Fatalf("expected PROJ-15 NOT to match PROJ-153")
	}
	if branchContainsIssueKey("feat/PROJ-000-cache", "PROJ-000") {
		t.Fatalf("expected placeholder issue key never to match")
	}
}

func TestAutoLinkAllFourLoopsAndStrictSelfFilter(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)
	// Configure a distinct personal git author alias (e.g. from a secondary dev machine)
	svc.mu.Lock()
	svc.cfg.Git.AuthorAliases = []string{"alice-workstation"}
	svc.mu.Unlock()

	// Mock GitLab server (authenticated as alice / alice@example.com)
	gitlabSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		ep := r.URL.EscapedPath()
		hasProj := func(slug string) bool {
			return strings.Contains(p, slug) || strings.Contains(ep, strings.ReplaceAll(slug, "/", "%2F"))
		}
		switch {
		case p == "/api/v4/user":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"username": "alice",
				"name":     "Alice",
				"email":    "alice@example.com",
			})
		case strings.Contains(p, "/repository/branches"):
			search := r.URL.Query().Get("search")
			switch {
			case hasProj("team/repo-b"):
				if strings.Contains(search, "feat/PROJ-000-multi") {
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{
							"name": "feat/PROJ-000-multi",
							"commit": map[string]any{
								"id":           "sha-b1",
								"author_name":  "Alice",
								"author_email": "alice@example.com",
							},
						},
					})
					return
				}
				if strings.Contains(search, "PROJ-301") {
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{
							"name": "fix/PROJ-301-cpu",
							"commit": map[string]any{
								"id":           "sha-301-alice",
								"author_name":  "Alice",
								"author_email": "alice@example.com",
							},
						},
						{
							"name": "fix/PROJ-301-colleague",
							"commit": map[string]any{
								"id":           "sha-301-bob",
								"author_name":  "Bob",
								"author_email": "bob@example.com",
							},
						},
						{
							"name": "fix/PROJ-3010-unrelated",
							"commit": map[string]any{
								"id":           "sha-3010",
								"author_name":  "Alice",
								"author_email": "alice@example.com",
							},
						},
					})
					return
				}
			case hasProj("team/repo-c"):
				if strings.Contains(search, "feat/PROJ-000-multi") {
					// Same branch name but authored by Bob -> must be rejected under strict self-only!
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{
							"name": "feat/PROJ-000-multi",
							"commit": map[string]any{
								"id":           "sha-c1",
								"author_name":  "Bob",
								"author_email": "bob@example.com",
							},
						},
					})
					return
				}
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case strings.Contains(p, "/merge_requests/") && strings.HasSuffix(p, "/commits"):
			if hasProj("team/repo-b") && strings.Contains(p, "/merge_requests/11/commits") {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"id":             "c-mr-alice-1",
						"title":          "feat: 【PROJ-000】新增跨仓同步配置",
						"author_name":    "Alice",
						"author_email":   "alice@example.com",
						"committed_date": "2026-12-04T10:00:00Z",
					},
					{
						"id":             "c-mr-bob-1",
						"title":          "chore: Bob merge commit should be ignored",
						"author_name":    "Bob",
						"author_email":   "bob@example.com",
						"committed_date": "2026-12-04T10:01:00Z",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case strings.Contains(p, "/repository/compare"):
			fromRef := r.URL.Query().Get("from")
			toRef := r.URL.Query().Get("to")
			if hasProj("team/repo-a") && fromRef == "master" && toRef == "fix/PROJ-101-fan" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"commits": []map[string]any{
						{
							"id":             "c-fan-alice-1",
							"title":          "fix: 【PROJ-101】修复风扇转速比为空",
							"author_name":    "alice-workstation",
							"author_email":   "alice-personal@example.net",
							"committed_date": "2026-12-04T09:30:00Z",
						},
						{
							"id":             "c-fan-alice-2",
							"title":          "test: 【PROJ-101】补充风扇单测",
							"author_name":    "Alice",
							"author_email":   "alice@example.com",
							"committed_date": "2026-12-04T09:45:00Z",
						},
						{
							"id":             "c-fan-bob-1",
							"title":          "fix: Bob commit on branch should be filtered",
							"author_name":    "Bob",
							"author_email":   "bob@example.com",
							"committed_date": "2026-12-04T09:50:00Z",
						},
					},
				})
				return
			}
			if hasProj("team/repo-b") && fromRef == "master" && toRef == "fix/PROJ-301-cpu" {
				// >50 commits simulates comparing against an ancient/unrelated base -> must be rejected by guard
				many := make([]map[string]any, 0, 55)
				for i := 0; i < 55; i++ {
					many = append(many, map[string]any{
						"id":             fmt.Sprintf("c-hist-%02d", i),
						"title":          "old base commit",
						"author_name":    "Alice",
						"author_email":   "alice@example.com",
						"committed_date": "2026-11-01T00:00:00Z",
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"commits": many})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"commits": []map[string]any{}})
		case strings.Contains(p, "/merge_requests"):
			br := r.URL.Query().Get("source_branch")
			if br == "feat/PROJ-000-multi" && hasProj("team/repo-b") {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"iid":           11,
						"title":         "feat: 【PROJ-000】Alice multi-repo MR",
						"state":         "opened",
						"source_branch": "feat/PROJ-000-multi",
						"target_branch": "master",
						"web_url":       "http://gitlab.local/team/repo-b/-/merge_requests/11",
						"author":        map[string]any{"username": "alice", "name": "Alice"},
						"references":    map[string]any{"full": "team/repo-b!11"},
					},
					{
						"iid":           12,
						"title":         "feat: 【PROJ-000】Bob MR on same branch",
						"state":         "opened",
						"source_branch": "feat/PROJ-000-multi",
						"target_branch": "master",
						"web_url":       "http://gitlab.local/team/repo-b/-/merge_requests/12",
						"author":        map[string]any{"username": "bob", "name": "Bob"},
						"references":    map[string]any{"full": "team/repo-b!12"},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gitlabSrv.Close()

	// Mock Jira server
	jiraSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/rest/api/2/myself":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "alice", "displayName": "Alice"})
			return
		case strings.HasPrefix(r.URL.Path, "/rest/api/2/issue/"):
			key := strings.TrimPrefix(r.URL.Path, "/rest/api/2/issue/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key": key,
				"fields": map[string]any{
					"summary": "Mock " + key,
					"status":  map[string]any{"name": "待解决"},
				},
			})
			return
		case r.URL.Path == "/rest/api/2/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issues": []map[string]any{
					{
						"key": "PROJ-201",
						"fields": map[string]any{
							"summary":  "【硬件中心】电源输出异常",
							"status":   map[string]any{"name": "待解决"},
							"assignee": map[string]any{"name": "alice", "displayName": "Alice"},
						},
					},
					{
						"key": "PROJ-202",
						"fields": map[string]any{
							"summary":  "【日志中心】关键词翻页异常",
							"status":   map[string]any{"name": "待解决"},
							"assignee": map[string]any{"name": "alice", "displayName": "Alice"},
						},
					},
					{
						"key": "PROJ-000",
						"fields": map[string]any{
							"summary":  "【硬件中心】占位单号不应归组",
							"status":   map[string]any{"name": "待解决"},
							"assignee": map[string]any{"name": "alice", "displayName": "Alice"},
						},
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer jiraSrv.Close()

	// Create GitLab & Jira connections + writable Bot + local Runner
	glConn, err := svc.CreateConnection(ctx, CreateConnectionInput{
		Name: "Mock-GitLab", Kind: "code_host", Driver: "gitlab",
		BaseURL: gitlabSrv.URL, AuthType: "pat", Secret: "gl-tok",
	})
	if err != nil {
		t.Fatalf("CreateConnection gitlab: %v", err)
	}
	jiraConn, err := svc.CreateConnection(ctx, CreateConnectionInput{
		Name: "Mock-Jira", Kind: "issue_tracker", Driver: "jira",
		BaseURL: jiraSrv.URL, AuthType: "pat", Secret: "jira-tok",
	})
	if err != nil {
		t.Fatalf("CreateConnection jira: %v", err)
	}
	botInst, err := svc.CreateBotInstance(ctx, BotInstanceInput{
		Name:    "AutoLinkBot",
		Driver:  "wecom_aibot",
		Roles:   []string{"all"},
		Options: map[string]string{"access_level": "read_write"},
	})
	if err != nil {
		t.Fatalf("CreateBotInstance: %v", err)
	}
	agRunner, err := svc.CreateAgentRunner(ctx, AgentRunnerInput{
		Name:            "Local-Test-Runner",
		Driver:          "generic_cli",
		ExecutionMode:   "local_runner",
		CommandTemplate: "echo ok",
	})
	if err != nil {
		t.Fatalf("CreateAgentRunner: %v", err)
	}

	// Register 3 remote_host repos (repo-a, repo-b, repo-c)
	store, _, _ := svc.requireStore()
	for _, rn := range []string{"repo-a", "repo-b", "repo-c"} {
		err := store.UpsertWorkspaceRepo(ctx, domain.WorkspaceRepo{
			WorkstationID: "remote:" + glConn.ID,
			SourceMode:    "remote_host",
			ConnectionID:  glConn.ID,
			Name:          rn,
			RelPath:       "team/" + rn,
			RepoPath:      "team/" + rn,
			Branch:        "master",
			RemoteURL:     gitlabSrv.URL + "/team/" + rn + ".git",
		})
		if err != nil {
			t.Fatalf("UpsertWorkspaceRepo %s: %v", rn, err)
		}
	}

	// Task 1: tests Loop 1 (AutoRun backlink) + Loop 2 (cross-repo same branch + self MR) + Loop 4 (issue -> self branch)
	t1, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "硬件专项",
		Status: "in_progress",
		AutoScope: &domain.TaskAutoScope{
			Enabled:           true,
			IssuePrefixes:     []string{"PROJ"},
			TitleKeywords:     []string{"硬件中心"},
			ActionMode:        "confirm_bot",
			DefaultTemplateID: "bugfix",
			DefaultRunnerID:   agRunner.ID,
			DefaultRepos:      []domain.RunRepoTarget{{RepoName: "repo-b", RepoPath: "team/repo-b", BaseBranch: "master"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateTask t1: %v", err)
	}
	// Bind one feature branch on repo-a and one public release branch
	_, _ = svc.BindRepo(ctx, t1.ID, BindRepoInput{RepoName: "repo-a", RepoPath: "team/repo-a", BranchName: "feat/PROJ-000-multi"})
	_, _ = svc.BindRepo(ctx, t1.ID, BindRepoInput{RepoName: "repo-a", RepoPath: "team/repo-a", BranchName: "release-5.2.0"})
	// Link a real issue PROJ-301 for Loop 4
	_, _ = svc.LinkRemote(ctx, t1.ID, CreateRemoteLinkInput{
		ConnectionID: jiraConn.ID,
		RemoteKind:   "issue",
		RemoteKey:    "PROJ-301",
		Title:        "CPU 问题",
	})

	// Seed an AutoRun on t1 that mounted PROJ-101 + PROJ-000 and created branch fix/PROJ-101-fan
	runDet, err := svc.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
		TaskID:     t1.ID,
		TemplateID: "bugfix",
		RunnerID:   agRunner.ID,
		Contract: domain.RunContract{
			Goal:          "修复 PROJ-101",
			WorkspaceMode: "worktree",
			Repos:         []domain.RunRepoTarget{{RepoName: "repo-a", RepoPath: "team/repo-a", BaseBranch: "master", WorkBranch: "fix/PROJ-101-fan"}},
			IssueRefs: []domain.RunIssueRef{
				{ConnectionID: jiraConn.ID, Key: "PROJ-101", Title: "风扇异常"},
				{ConnectionID: jiraConn.ID, Key: "PROJ-000", Title: "占位单"},
			},
		},
	})
	if err != nil {
		t.Fatalf("EnqueueAutoRun: %v", err)
	}
	// Verify Loop 1 on enqueue immediately wrote PROJ-101 and ignored PROJ-000
	t1Detail0, _ := svc.GetTaskDetail(ctx, t1.ID)
	has101, has000 := false, false
	for _, rl := range t1Detail0.RemoteLinks {
		if rl.RemoteKey == "PROJ-101" {
			has101 = true
		}
		if rl.RemoteKey == "PROJ-000" {
			has000 = true
		}
	}
	if !has101 || has000 {
		t.Fatalf("Loop 1 enqueue expected PROJ-101 linked and PROJ-000 skipped, got links=%+v", t1Detail0.RemoteLinks)
	}
	// Mark run succeeded with branch so AutoLinkTask backfills its branch
	_, _ = store.UpdateAutoRun(ctx, runDet.Run.ID, func(cur *domain.AutoRun) error {
		cur.Status = "succeeded"
		cur.WorkBranch = "fix/PROJ-101-fan"
		cur.Contract.Repos[0].WorkBranch = "fix/PROJ-101-fan"
		return nil
	})
	// Seed an existing auto_runner placeholder commit link for c-fan-alice-1 to verify in-place upgrade without duplicate SHA
	_, err = store.CreateCommitLink(ctx, domain.CommitLink{
		ID:         "cl-placeholder-fan-1",
		TaskID:     t1.ID,
		RepoName:   "repo-a",
		BranchName: "fix/PROJ-101-fan",
		SHA:        "c-fan-alice-1",
		Title:      "ai(bugfix): [PROJ-101] 批量任务占位标题",
		Author:     "auto_runner",
		Source:     "auto_runner",
		CreatedAt:  time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("CreateCommitLink placeholder: %v", err)
	}

	// Task 2: tests Loop 3 auto_enqueue mode
	t2, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:  "日志专项",
		Status: "in_progress",
		AutoScope: &domain.TaskAutoScope{
			Enabled:           true,
			IssuePrefixes:     []string{"PROJ"},
			TitleKeywords:     []string{"日志中心"},
			ActionMode:        "auto_enqueue",
			DefaultTemplateID: "bugfix",
			DefaultRunnerID:   agRunner.ID,
			DefaultRepos:      []domain.RunRepoTarget{{RepoName: "repo-b", RepoPath: "team/repo-b", BaseBranch: "master"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateTask t2: %v", err)
	}

	// Execute full RunAutoLinkCycle (Loops 1 + 2 + 3 + 4)
	cycleRes, err := svc.RunAutoLinkCycle(ctx)
	if err != nil {
		t.Fatalf("RunAutoLinkCycle: %v", err)
	}
	if cycleRes.JiraIssuesTriaged != 2 {
		t.Fatalf("expected 2 Jira issues triaged (PROJ-201 & PROJ-202, skipping PROJ-000), got %+v", cycleRes)
	}
	if cycleRes.BotConfirmStaged != 1 {
		t.Fatalf("expected 1 bot confirmation staged for PROJ-201, got %+v", cycleRes)
	}
	if cycleRes.AutoRunsEnqueued != 1 {
		t.Fatalf("expected 1 auto-enqueued run for PROJ-202, got %+v", cycleRes)
	}
	if cycleRes.AutoRunBranchesBound != 1 {
		t.Fatalf("expected 1 AutoRun branch backlinked (fix/PROJ-101-fan), got %+v", cycleRes)
	}
	if cycleRes.CrossRepoBranches != 1 {
		t.Fatalf("expected 1 cross-repo branch bound (repo-b@feat/PROJ-000-multi, rejecting Bob's repo-c), got %+v", cycleRes)
	}
	if cycleRes.IssueBranchesBound != 1 {
		t.Fatalf("expected 1 issue branch bound (repo-b@fix/PROJ-301-cpu, rejecting Bob & PROJ-3010), got %+v", cycleRes)
	}
	if cycleRes.MRsDiscovered != 1 {
		t.Fatalf("expected 1 self-authored MR discovered (team/repo-b!11, rejecting Bob's !12), got %+v", cycleRes)
	}
	if cycleRes.RemoteCommitsBound != 2 || cycleRes.RemoteCommitsUpgraded != 1 {
		t.Fatalf("expected Loop 5 to bind 2 new self commits (c-mr-alice-1, c-fan-alice-2) and upgrade 1 auto_runner placeholder (c-fan-alice-1), got %+v", cycleRes)
	}

	// Verify Task 1 bindings & links in detail
	t1Detail, err := svc.GetTaskDetail(ctx, t1.ID)
	if err != nil {
		t.Fatalf("GetTaskDetail t1: %v", err)
	}
	bound := map[string]bool{}
	for _, rb := range t1Detail.Repos {
		bound[rb.RepoName+"@"+rb.BranchName] = true
	}
	for _, want := range []string{"repo-a@fix/PROJ-101-fan", "repo-b@feat/PROJ-000-multi", "repo-b@fix/PROJ-301-cpu"} {
		if !bound[want] {
			t.Fatalf("expected binding %q present, got %+v", want, bound)
		}
	}
	for _, forbid := range []string{"repo-c@feat/PROJ-000-multi", "repo-b@fix/PROJ-301-colleague", "repo-b@fix/PROJ-3010-unrelated"} {
		if bound[forbid] {
			t.Fatalf("expected binding %q NOT present, got %+v", forbid, bound)
		}
	}
	foundMR11, foundMR12, found201 := false, false, false
	for _, rl := range t1Detail.RemoteLinks {
		if rl.RemoteKey == "team/repo-b!11" {
			foundMR11 = true
		}
		if rl.RemoteKey == "team/repo-b!12" {
			foundMR12 = true
		}
		if rl.RemoteKey == "PROJ-201" {
			found201 = true
		}
	}
	if !foundMR11 || foundMR12 || !found201 {
		t.Fatalf("unexpected remote links on t1: mr11=%v mr12=%v proj201=%v links=%+v", foundMR11, foundMR12, found201, t1Detail.RemoteLinks)
	}

	// Verify Loop 5 commits: strictly self-authored, upgraded in-place without SHA duplication, and >50-commit base guard respected
	if len(t1Detail.Commits) != 3 {
		t.Fatalf("expected exactly 3 commits on t1 (no duplicates, no Bob commits, no >50 hist commits), got %d: %+v", len(t1Detail.Commits), t1Detail.Commits)
	}
	commitBySHA := map[string]domain.CommitLink{}
	for _, cm := range t1Detail.Commits {
		commitBySHA[cm.SHA] = cm
	}
	if upgraded, ok := commitBySHA["c-fan-alice-1"]; !ok || upgraded.Title != "fix: 【PROJ-101】修复风扇转速比为空" || upgraded.Author != "alice-workstation" || upgraded.Source != "gitlab_remote" {
		t.Fatalf("expected c-fan-alice-1 upgraded in-place from auto_runner placeholder via git.author_aliases, got %+v", upgraded)
	}
	if _, ok := commitBySHA["c-fan-alice-2"]; !ok {
		t.Fatalf("expected c-fan-alice-2 bound via compare API, got %+v", commitBySHA)
	}
	if _, ok := commitBySHA["c-mr-alice-1"]; !ok {
		t.Fatalf("expected c-mr-alice-1 bound via MR commits API, got %+v", commitBySHA)
	}
	for _, forbidSHA := range []string{"c-mr-bob-1", "c-fan-bob-1", "c-hist-00"} {
		if _, exists := commitBySHA[forbidSHA]; exists {
			t.Fatalf("expected %q NOT bound, got %+v", forbidSHA, commitBySHA[forbidSHA])
		}
	}

	// Verify proactive bot pending action for PROJ-201 can be confirmed by a real user in WeCom!
	pending, err := store.ListBotPendingActions(ctx, botInst.ID, proactiveBotSenderKey, "pending", 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 proactive pending action, got len=%d err=%v", len(pending), err)
	}
	_, confirmReply, err := svc.ConfirmBotPendingAction(ctx, botInst, "owner-wechat-id", pending[0].ShortCode)
	if err != nil {
		t.Fatalf("ConfirmBotPendingAction failed: %v", err)
	}
	if !strings.Contains(confirmReply, "PROJ-201") {
		t.Fatalf("expected confirmation reply to mention PROJ-201, got %q", confirmReply)
	}

	// Verify Task 2 has auto-enqueued AutoRun for PROJ-202
	t2Runs, _ := store.ListAutoRuns(ctx, t2.ID, "", 10)
	if len(t2Runs) != 1 || len(t2Runs[0].Contract.IssueRefs) != 1 || t2Runs[0].Contract.IssueRefs[0].Key != "PROJ-202" {
		t.Fatalf("expected 1 auto-enqueued run for PROJ-202 on t2, got %+v", t2Runs)
	}
}
