package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/runner"
)

func TestCreateAutoRunFromTemplate_PerItemReposAndBackfill(t *testing.T) {
	svc := setupPhase1BotTestService(t)
	store, _, err := svc.requireStore()
	if err != nil {
		t.Fatalf("requireStore: %v", err)
	}
	ctx := context.Background()

	// Seed a parent task that already has repo-alpha bound (simulating taskDetail.Repos[0]).
	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "多仓并行审读与修复专项", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	now := time.Now().UTC()
	if _, err := store.CreateRepoBinding(ctx, domain.RepoBinding{
		ID:         "rb-alpha",
		TaskID:     task.ID,
		RepoName:   "repo-alpha",
		RepoPath:   "group/repo-alpha",
		BranchName: "fix/alpha-old",
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("CreateRepoBinding: %v", err)
	}

	// Register two remote_host workspace repos (repo-alpha, repo-beta, repo-gamma)
	for _, r := range []struct {
		id, name, path, url string
	}{
		{"wr-alpha", "repo-alpha", "group/repo-alpha", "https://git.example.com/group/repo-alpha.git"},
		{"wr-beta", "repo-beta", "group/repo-beta", "https://git.example.com/group/repo-beta.git"},
		{"wr-gamma", "repo-gamma", "cloud/repo-gamma", "https://git.example.com/cloud/repo-gamma.git"},
	} {
		if err := store.UpsertWorkspaceRepo(ctx, domain.WorkspaceRepo{
			ID:            r.id,
			WorkstationID: "ws-remote",
			Name:          r.name,
			RepoPath:      r.path,
			RemoteURL:     r.url,
			SourceMode:    "remote_host",
			UpdatedAt:     now,
		}); err != nil {
			t.Fatalf("UpsertWorkspaceRepo %s: %v", r.name, err)
		}
	}

	// 1. Verify resolveTemplateItemTargets isolates per-item repo & target_ref for multi-repo audit batch
	reposAlpha, _ := svc.resolveTemplateItemTargets(ctx, store, map[string]any{
		"repo_name":  "repo-alpha",
		"base_ref":   "origin/main",
		"target_ref": "fix/alpha-guard",
	}, "", "")
	reposBeta, _ := svc.resolveTemplateItemTargets(ctx, store, map[string]any{
		"repo_name":  "repo-beta",
		"base_ref":   "origin/master",
		"target_ref": "fix/beta-cleanup",
	}, "", "")

	if len(reposAlpha) != 1 || reposAlpha[0].RepoPath != "group/repo-alpha" || reposAlpha[0].BaseBranch != "fix/alpha-guard" {
		t.Fatalf("unexpected reposAlpha: %+v", reposAlpha)
	}
	if len(reposBeta) != 1 || reposBeta[0].RepoPath != "group/repo-beta" || reposBeta[0].BaseBranch != "fix/beta-cleanup" {
		t.Fatalf("unexpected reposBeta (must NOT inherit repo-alpha): %+v", reposBeta)
	}

	// 2. Verify target_repos + per-repo base_branch map + real issue_key extraction
	multiRepos, issues := svc.resolveTemplateItemTargets(ctx, store, map[string]any{
		"issue_key":    "PROJ-615",
		"target_repos": "repo-gamma, repo-beta",
		"base_branch":  "repo-gamma:release-main, repo-beta:master",
	}, "", "")
	if len(multiRepos) != 2 {
		t.Fatalf("expected 2 resolved repos, got %+v", multiRepos)
	}
	if multiRepos[0].RepoPath != "cloud/repo-gamma" || multiRepos[0].BaseBranch != "release-main" {
		t.Fatalf("unexpected first multi repo: %+v", multiRepos[0])
	}
	if multiRepos[1].RepoPath != "group/repo-beta" || multiRepos[1].BaseBranch != "master" {
		t.Fatalf("unexpected second multi repo: %+v", multiRepos[1])
	}
	if len(issues) != 1 || issues[0].Key != "PROJ-615" {
		t.Fatalf("expected issue PROJ-615, got %+v", issues)
	}

	// 3. Verify backfillOutcomeGitRefsFromOutput populates WorkBranch/CommitSHA/RepoResults when worktree sync missed them
	out := runner.ExecuteOutcome{
		Status: "succeeded",
		OutputMD: "已完成修复并推送至远端分支 `fix/PROJ-615-clarify-dialog`，提交链接：" +
			"https://git.example.com/cloud/repo-gamma/-/commit/088486d3a4d0e59901f942c7f7a567163ed6adda",
	}
	svc.backfillOutcomeGitRefsFromOutput(ctx, store, domain.AutoRun{TaskID: task.ID}, &out)
	if out.WorkBranch != "fix/PROJ-615-clarify-dialog" {
		t.Fatalf("expected backfilled WorkBranch, got %q", out.WorkBranch)
	}
	if out.CommitSHA != "088486d3a4d0e59901f942c7f7a567163ed6adda" {
		t.Fatalf("expected backfilled CommitSHA, got %q", out.CommitSHA)
	}
	if len(out.RepoResults) != 1 || out.RepoResults[0].RepoName != "repo-gamma" || out.RepoResults[0].CommitSHA != out.CommitSHA {
		t.Fatalf("unexpected backfilled RepoResults: %+v", out.RepoResults)
	}
}

func TestInspectionAndBlockedAlert_StrictBlockedCategoryOnly(t *testing.T) {
	svc := setupPhase1BotTestService(t)
	ctx := context.Background()

	// Task 1: actually blocked
	if _, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:   "真实阻塞任务",
		Status:  "blocked",
		Blocker: "网关路由缺失",
	}); err != nil {
		t.Fatalf("CreateTask t1: %v", err)
	}

	// Task 2: in_progress with a lingering Blocker text (should NOT be counted as blocked in inspection!)
	if _, err := svc.CreateTask(ctx, CreateTaskInput{
		Title:   "进行中但有遗留提示的任务",
		Status:  "in_progress",
		Blocker: "缺少离线验证节点",
	}); err != nil {
		t.Fatalf("CreateTask t2: %v", err)
	}

	_, md, hasItems := svc.buildInspectionMarkdownDetailed(ctx, map[string]string{
		"include_tasks":  "true",
		"include_issues": "false",
		"include_mrs":    "false",
	})
	if !hasItems {
		t.Fatalf("expected inspection hasItems=true")
	}
	if !strings.Contains(md, "阻塞任务（1）") || !strings.Contains(md, "真实阻塞任务") {
		t.Fatalf("expected exactly 1 blocked task in inspection, got:\n%s", md)
	}
	if strings.Contains(md, "进行中但有遗留提示的任务") {
		t.Fatalf("non-blocked task with Blocker text must NOT appear under blocked section:\n%s", md)
	}

	_, alertMD, hasBlocked := svc.buildBlockedTaskAlertMarkdownDetailed(ctx, nil)
	if !hasBlocked || !strings.Contains(alertMD, "真实阻塞任务") || strings.Contains(alertMD, "进行中但有遗留提示的任务") {
		t.Fatalf("unexpected blocked alert output:\n%s", alertMD)
	}
}

func TestBotToolTruncation_HeadTailAndNewestFirstComments(t *testing.T) {
	longText := strings.Repeat("HEAD-", 400) + "MIDDLE" + strings.Repeat("-TAIL", 400)
	res := truncateHeadTailRunes(longText, 100, 100)
	if !strings.HasPrefix(res, "HEAD-") || !strings.HasSuffix(res, "-TAIL") || !strings.Contains(res, "中间省略") {
		t.Fatalf("truncateHeadTailRunes did not preserve both head and tail: %q", res)
	}

	// Ensure capBotToolOutput budget allows large newest-first comment payloads without slicing off recent entries.
	comments := []components.OrchestratorIssueComment{
		{ID: "c1", AuthorName: "bot", Content: strings.Repeat("旧阻塞报告", 2500), CreatedAt: "2026-12-22T13:00:00Z"},
		{ID: "c2", AuthorName: "user", Content: "使用最新镜像续跑", CreatedAt: "2026-12-22T14:14:00Z"},
		{ID: "c3", AuthorName: "bot", Content: "续跑完成：18 PASS / 6 FAIL，失败用例 TC-999 原因：权限码缺失", CreatedAt: "2026-12-22T15:05:00Z"},
	}
	ordered := make([]map[string]any, 0, len(comments))
	for i := len(comments) - 1; i >= 0; i-- {
		rank := len(comments) - 1 - i
		content := comments[i].Content
		if rank < 2 {
			content = truncateHeadTailRunes(content, 3600, 2400)
		} else {
			content = truncateHeadTailRunes(content, 700, 500)
		}
		ordered = append(ordered, map[string]any{"id": comments[i].ID, "content": content})
	}
	raw, _ := json.Marshal(map[string]any{"newest_first": true, "comments": ordered})
	capped := capBotToolOutput(string(raw), 18000)
	if !strings.Contains(capped, "TC-999 原因：权限码缺失") || !strings.Contains(capped, "使用最新镜像续跑") {
		t.Fatalf("latest comments were truncated from capped output: %s", capped)
	}
}
