// 本文件实现后台多回路自动关联引擎（Auto-Link）：围绕活跃任务自动回填 AutoRun 关联（Loop 1）、
// 跨仓同名特性分支扩散（Loop 2）、按任务 AutoScope 分流外部工单（Loop 3）、按工单号发现远端分支（Loop 4）、
// 采集特性分支独占提交（Loop 5）及同步外部编排执行记录（Loop 6）。
// 关键不变量：所有自动发现均严格遵守「本人身份 Fail-Closed 校验」与「排除公共基线分支」安全红线，
// 并结合防重入互斥锁与负缓存/终态冷却 TTL 控制远端 API 调用频次。
package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

const (
	proactiveBotSenderKey           = "*"
	codeHostUserCacheTTL            = 10 * time.Minute
	proactiveActionTTL              = 24 * time.Hour
	terminalLinkRefreshTTL          = 6 * time.Hour
	wikiLinkRefreshTTL              = 30 * time.Minute
	branchMissCooldownTTL           = 30 * time.Minute
	terminalBranchCommitCooldownTTL = 6 * time.Hour
	autoLinkSettledMaxEntries       = 5000
	autoLinkSettledMaxTTL           = terminalBranchCommitCooldownTTL
	cronExecutedRetentionTTL        = 2 * time.Hour
)

// isAutoLinkSettled 判断指定查询键是否处于冷却期（负缓存或终态静默窗口）内，
// 避免定时周期对已确认无结果或已终态的分支/MR 重复发起远端 API 请求。
func (s *Service) isAutoLinkSettled(key string, ttl time.Duration) bool {
	s.autoLinkCacheMu.RLock()
	t, ok := s.autoLinkSettledAt[key]
	s.autoLinkCacheMu.RUnlock()
	return ok && time.Since(t) < ttl
}

// markAutoLinkSettled 记录查询键的冷却时间戳，并在达到容量硬上限时自动清理过期项或驱逐最旧项，
// 保证常驻服务下内存占用有界。
func (s *Service) markAutoLinkSettled(key string) {
	s.markAutoLinkSettledAt(key, time.Now())
}

func (s *Service) markAutoLinkSettledAt(key string, now time.Time) {
	s.autoLinkCacheMu.Lock()
	defer s.autoLinkCacheMu.Unlock()
	if s.autoLinkSettledAt == nil {
		s.autoLinkSettledAt = map[string]time.Time{}
	}
	s.autoLinkSettledAt[key] = now
	if len(s.autoLinkSettledAt) > autoLinkSettledMaxEntries {
		s.evictAutoLinkSettledLocked(now)
	}
}

// evictAutoLinkSettledLocked 先淘汰超过最大 TTL（6h）的过期键；若仍超过硬上限（5000 条），
// 按时间戳由旧到新驱逐多余条目直至回落到上限以内。
func (s *Service) evictAutoLinkSettledLocked(now time.Time) int {
	removed := 0
	for k, t := range s.autoLinkSettledAt {
		if now.Sub(t) >= autoLinkSettledMaxTTL {
			delete(s.autoLinkSettledAt, k)
			removed++
		}
	}
	overflow := len(s.autoLinkSettledAt) - autoLinkSettledMaxEntries
	if overflow <= 0 {
		return removed
	}
	type kv struct {
		key string
		ts  time.Time
	}
	items := make([]kv, 0, len(s.autoLinkSettledAt))
	for k, t := range s.autoLinkSettledAt {
		items = append(items, kv{key: k, ts: t})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ts.Before(items[j].ts) })
	for i := 0; i < overflow && i < len(items); i++ {
		delete(s.autoLinkSettledAt, items[i].key)
		removed++
	}
	return removed
}

var placeholderIssueKeyRe = regexp.MustCompile(`^[A-Z][A-Z0-9]+-0+$`)

type cachedCodeHostUser struct {
	user     components.CodeHostUser
	loadedAt time.Time
}

// AutoLinkTaskResult 汇总单任务执行自动关联后的各维度新增与更新计数。
type AutoLinkTaskResult struct {
	TaskID                string   `json:"task_id"`
	AutoRunIssuesLinked   int      `json:"auto_run_issues_linked"`
	AutoRunBranchesBound  int      `json:"auto_run_branches_bound"`
	CrossRepoBranches     int      `json:"cross_repo_branches_bound"`
	IssueBranchesBound    int      `json:"issue_branches_bound"`
	RemoteCommitsBound    int      `json:"remote_commits_bound"`
	RemoteCommitsUpgraded int      `json:"remote_commits_upgraded"`
	MRsDiscovered         int      `json:"mrs_discovered"`
	MRsUpdated            int      `json:"mrs_updated"`
	IssuesUpdated         int      `json:"issues_updated"`
	Warnings              []string `json:"warnings,omitempty"`
}

// AutoLinkCycleResult 汇总全量定时自动关联周期覆盖所有活跃任务的执行统计。
type AutoLinkCycleResult struct {
	TasksScanned          int      `json:"tasks_scanned"`
	JiraIssuesTriaged     int      `json:"jira_issues_triaged"`
	BotConfirmStaged      int      `json:"bot_confirm_staged"`
	AutoRunsEnqueued      int      `json:"auto_runs_enqueued"`
	AutoRunIssuesLinked   int      `json:"auto_run_issues_linked"`
	AutoRunBranchesBound  int      `json:"auto_run_branches_bound"`
	CrossRepoBranches     int      `json:"cross_repo_branches_bound"`
	IssueBranchesBound    int      `json:"issue_branches_bound"`
	RemoteCommitsBound    int      `json:"remote_commits_bound"`
	RemoteCommitsUpgraded int      `json:"remote_commits_upgraded"`
	MRsDiscovered         int      `json:"mrs_discovered"`
	Warnings              []string `json:"warnings,omitempty"`
}

type autoEnqueueIssuePayload struct {
	TaskID      string              `json:"task_id"`
	TaskTitle   string              `json:"task_title"`
	IssueKey    string              `json:"issue_key"`
	IssueTitle  string              `json:"issue_title"`
	EnqueueSpec EnqueueAutoRunInput `json:"enqueue_spec"`
}

// isPlaceholderIssueKey 识别诸如 "PROJ-000"、"TEAM-0" 等占位工单号，
// 防止将其误当作真实工单键触发跨仓分支发现或任务关联。
func isPlaceholderIssueKey(key string) bool {
	k := strings.ToUpper(strings.TrimSpace(key))
	if k == "" {
		return true
	}
	return placeholderIssueKeyRe.MatchString(k)
}

// isPublicOrBaseBranch 过滤通用主干/发布分支以及用户配置的自定义通配符规则（如 "r-*"），
// 确保这些公共基线分支绝不会参与跨仓特性分支扩散或 MR 自动发现。
func isPublicOrBaseBranch(branch, repoDefault string, extraPatterns ...string) bool {
	b := strings.ToLower(strings.TrimSpace(branch))
	if b == "" || b == "head" || b == "main" || b == "master" || b == "develop" || b == "dev" {
		return true
	}
	if def := strings.ToLower(strings.TrimSpace(repoDefault)); def != "" && b == def {
		return true
	}
	for _, pfx := range []string{"release/", "release-"} {
		if strings.HasPrefix(b, pfx) {
			return true
		}
	}
	for _, rawPat := range extraPatterns {
		if matchBranchPattern(b, rawPat) {
			return true
		}
	}
	return false
}

// matchBranchPattern matches a lowercased branch name against a simple wildcard
// pattern ("*" matches any sequence including "/").
func matchBranchPattern(branchLower, rawPattern string) bool {
	pat := strings.ToLower(strings.TrimSpace(rawPattern))
	if pat == "" {
		return false
	}
	if !strings.Contains(pat, "*") {
		return branchLower == pat
	}
	parts := strings.Split(pat, "*")
	cur := branchLower
	if parts[0] != "" {
		if !strings.HasPrefix(cur, parts[0]) {
			return false
		}
		cur = cur[len(parts[0]):]
	}
	last := parts[len(parts)-1]
	if last != "" {
		if !strings.HasSuffix(cur, last) {
			return false
		}
		cur = cur[:len(cur)-len(last)]
	}
	for _, mid := range parts[1 : len(parts)-1] {
		if mid == "" {
			continue
		}
		idx := strings.Index(cur, mid)
		if idx < 0 {
			return false
		}
		cur = cur[idx+len(mid):]
	}
	return true
}

// branchContainsIssueKey 对分支名或文本执行带字母数字边界保护的大小写无关匹配，
// 防止短工单号（如 "PROJ-15"）误命中更长编号（如 "fix/PROJ-153-xxx"）。
func branchContainsIssueKey(branch, issueKey string) bool {
	b := strings.ToUpper(strings.TrimSpace(branch))
	k := strings.ToUpper(strings.TrimSpace(issueKey))
	if b == "" || k == "" || isPlaceholderIssueKey(k) {
		return false
	}
	searchFrom := 0
	for {
		idx := strings.Index(b[searchFrom:], k)
		if idx < 0 {
			return false
		}
		abs := searchFrom + idx
		leftOK := abs == 0 || !isASCIIAlphaNum(rune(b[abs-1]))
		rightPos := abs + len(k)
		rightOK := rightPos >= len(b) || !isASCIIAlphaNum(rune(b[rightPos]))
		if leftOK && rightOK {
			return true
		}
		searchFrom = abs + 1
		if searchFrom >= len(b) {
			return false
		}
	}
}

func isASCIIAlphaNum(r rune) bool {
	return (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}

func normalizeTaskAutoScope(in *domain.TaskAutoScope) *domain.TaskAutoScope {
	if in == nil {
		return nil
	}
	out := &domain.TaskAutoScope{
		Enabled:           in.Enabled,
		DefaultTemplateID: strings.TrimSpace(in.DefaultTemplateID),
		DefaultRunnerID:   strings.TrimSpace(in.DefaultRunnerID),
		ExtraContext:      strings.TrimSpace(in.ExtraContext),
	}
	seenPfx := map[string]bool{}
	for _, p := range in.IssuePrefixes {
		clean := strings.ToUpper(strings.TrimRight(strings.TrimSpace(p), "-"))
		if clean == "" || seenPfx[clean] {
			continue
		}
		seenPfx[clean] = true
		out.IssuePrefixes = append(out.IssuePrefixes, clean)
	}
	seenKW := map[string]bool{}
	for _, kw := range in.TitleKeywords {
		clean := strings.TrimSpace(kw)
		low := strings.ToLower(clean)
		if clean == "" || seenKW[low] {
			continue
		}
		seenKW[low] = true
		out.TitleKeywords = append(out.TitleKeywords, clean)
	}
	mode := strings.ToLower(strings.TrimSpace(in.ActionMode))
	switch mode {
	case "link_only", "confirm_bot", "auto_enqueue":
		out.ActionMode = mode
	default:
		if out.Enabled {
			out.ActionMode = "confirm_bot"
		}
	}
	for _, r := range in.DefaultRepos {
		rp := strings.TrimSpace(r.RepoPath)
		rn := strings.TrimSpace(r.RepoName)
		if rp == "" && rn == "" {
			continue
		}
		if rn == "" {
			rn = filepath.Base(strings.TrimRight(rp, "/"))
		}
		out.DefaultRepos = append(out.DefaultRepos, domain.RunRepoTarget{
			RepoName:   rn,
			RepoPath:   rp,
			BaseBranch: strings.TrimSpace(r.BaseBranch),
		})
	}
	if !out.Enabled && len(out.IssuePrefixes) == 0 && len(out.TitleKeywords) == 0 &&
		out.ActionMode == "" && out.DefaultTemplateID == "" && out.DefaultRunnerID == "" &&
		len(out.DefaultRepos) == 0 && out.ExtraContext == "" {
		return nil
	}
	return out
}

func matchesTaskAutoScope(scope *domain.TaskAutoScope, issueKey, issueTitle string) bool {
	if scope == nil || !scope.Enabled {
		return false
	}
	key := strings.ToUpper(strings.TrimSpace(issueKey))
	if key == "" || isPlaceholderIssueKey(key) {
		return false
	}
	if len(scope.IssuePrefixes) == 0 && len(scope.TitleKeywords) == 0 {
		return false
	}
	if len(scope.IssuePrefixes) > 0 {
		prefix := key
		if idx := strings.IndexByte(key, '-'); idx > 0 {
			prefix = key[:idx]
		}
		matchedPrefix := false
		for _, p := range scope.IssuePrefixes {
			if strings.EqualFold(strings.TrimRight(p, "-"), prefix) {
				matchedPrefix = true
				break
			}
		}
		if !matchedPrefix {
			return false
		}
	}
	if len(scope.TitleKeywords) > 0 {
		lowTitle := strings.ToLower(strings.TrimSpace(issueTitle))
		matchedKW := false
		for _, kw := range scope.TitleKeywords {
			if strings.Contains(lowTitle, strings.ToLower(strings.TrimSpace(kw))) {
				matchedKW = true
				break
			}
		}
		if !matchedKW {
			return false
		}
	}
	return true
}

func (s *Service) resolveCodeHostCurrentUser(ctx context.Context, conn domain.IntegrationConnection) (components.CodeHostUser, bool) {
	s.mu.RLock()
	if s.codeHostUserCache != nil {
		if c, ok := s.codeHostUserCache[conn.ID]; ok && time.Since(c.loadedAt) < codeHostUserCacheTTL {
			s.mu.RUnlock()
			return c.user, c.user.Username != "" || c.user.Email != "" || c.user.Name != ""
		}
	}
	s.mu.RUnlock()

	var (
		user components.CodeHostUser
		err  error
	)
	uCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	client, cerr := s.openCodeHost(uCtx, conn)
	if cerr != nil {
		return components.CodeHostUser{}, false
	}
	user, err = client.GetCurrentUser(uCtx)
	if err != nil {
		if uname := strings.TrimSpace(conn.Username); uname != "" {
			user = components.CodeHostUser{Username: uname}
		} else {
			return components.CodeHostUser{}, false
		}
	}
	if user.Username == "" && strings.TrimSpace(conn.Username) != "" {
		user.Username = strings.TrimSpace(conn.Username)
	}

	s.mu.Lock()
	if s.codeHostUserCache == nil {
		s.codeHostUserCache = map[string]cachedCodeHostUser{}
	}
	s.codeHostUserCache[conn.ID] = cachedCodeHostUser{user: user, loadedAt: time.Now()}
	s.mu.Unlock()
	return user, user.Username != "" || user.Email != "" || user.Name != ""
}

// matchesCodeHostIdentity 严格校验候选作者标识（用户名、姓名或邮箱前缀）是否归属当前认证用户
// 或用户配置的 git.author_aliases。当无法解析当前认证身份时遵循 Fail-Closed 原则直接返回 false，
// 防止将团队其他成员的分支/MR/提交错误关联到本人任务。
func matchesCodeHostIdentity(user components.CodeHostUser, connUsername string, authorAliases []string, candidates ...string) bool {
	allowed := map[string]bool{}
	add := func(v string) {
		s := strings.ToLower(strings.TrimSpace(v))
		if s == "" {
			return
		}
		allowed[s] = true
		if at := strings.IndexByte(s, '@'); at > 0 {
			allowed[s[:at]] = true
		}
	}
	add(user.Username)
	add(user.Name)
	add(user.Email)
	add(connUsername)
	if len(allowed) == 0 {
		return false
	}
	for _, alias := range authorAliases {
		add(alias)
	}
	for _, raw := range candidates {
		c := strings.ToLower(strings.TrimSpace(raw))
		if c == "" {
			continue
		}
		if allowed[c] {
			return true
		}
		if at := strings.IndexByte(c, '@'); at > 0 && allowed[c[:at]] {
			return true
		}
	}
	return false
}

// --- Loop 1: AutoRun -> Parent Task Backlinks (Issues + Branches + MRs) ---

func (s *Service) syncAutoRunBacklinksToTask(ctx context.Context, run domain.AutoRun, includeBranchesAndMR bool) (issuesLinked, branchesBound int) {
	store, _, err := s.requireStore()
	if err != nil || strings.TrimSpace(run.TaskID) == "" {
		return 0, 0
	}
	if _, err := store.GetTask(ctx, run.TaskID); err != nil {
		return 0, 0
	}

	existingLinks, _ := store.ListRemoteLinks(ctx, run.TaskID)
	existingIssueKeys := map[string]bool{}
	for _, l := range existingLinks {
		if l.RemoteKind == "issue" {
			existingIssueKeys[strings.ToUpper(strings.TrimSpace(l.RemoteKey))] = true
		}
	}

	conns, _ := store.ListConnections(ctx, "")
	defaultJiraConnID := ""
	connByID := map[string]domain.IntegrationConnection{}
	for _, c := range conns {
		connByID[c.ID] = c
		if c.Enabled && c.Kind == "issue_tracker" && defaultJiraConnID == "" {
			defaultJiraConnID = c.ID
		}
	}

	now := time.Now().UTC()
	for _, ir := range run.Contract.IssueRefs {
		key := strings.ToUpper(strings.TrimSpace(ir.Key))
		if key == "" || isPlaceholderIssueKey(key) {
			continue
		}
		connID := strings.TrimSpace(ir.ConnectionID)
		if connID == "" {
			connID = defaultJiraConnID
		}
		if connID == "" {
			continue
		}
		webURL := strings.TrimSpace(ir.WebURL)
		if webURL == "" {
			if c, ok := connByID[connID]; ok && strings.TrimSpace(c.BaseURL) != "" {
				webURL = strings.TrimRight(c.BaseURL, "/") + "/browse/" + key
			}
		}
		wasPresent := existingIssueKeys[key]
		if _, uerr := store.UpsertRemoteLink(ctx, domain.RemoteLink{
			ID:           uuid.NewString(),
			TaskID:       run.TaskID,
			ConnectionID: connID,
			RemoteKind:   "issue",
			RemoteKey:    key,
			Title:        strings.TrimSpace(ir.Title),
			WebURL:       webURL,
			SyncedAt:     now,
			CreatedAt:    now,
		}); uerr == nil {
			existingIssueKeys[key] = true
			if !wasPresent {
				issuesLinked++
			}
		}
	}

	if !includeBranchesAndMR {
		return issuesLinked, 0
	}

	existingBindings, _ := store.ListRepoBindings(ctx, run.TaskID)
	boundKey := map[string]bool{}
	for _, rb := range existingBindings {
		boundKey[strings.ToLower(strings.TrimSpace(rb.RepoName))+"|"+strings.TrimSpace(rb.BranchName)] = true
	}

	allWRs, _ := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})
	wrByName := map[string]domain.WorkspaceRepo{}
	wrByPath := map[string]domain.WorkspaceRepo{}
	for _, w := range allWRs {
		if n := strings.ToLower(strings.TrimSpace(w.Name)); n != "" {
			if _, ok := wrByName[n]; !ok || w.SourceMode == "remote_host" {
				wrByName[n] = w
			}
		}
		if p := strings.ToLower(remoteRepoProjectSlug(w)); p != "" {
			wrByPath[p] = w
		}
		if p := strings.ToLower(strings.TrimSpace(w.RelPath)); p != "" {
			wrByPath[p] = w
		}
	}

	basePatterns := s.Config().Git.BaseBranchPatterns
	bindOne := func(repoName, repoPath, branchName string) {
		br := strings.TrimSpace(branchName)
		if br == "" || isPublicOrBaseBranch(br, "", basePatterns...) {
			return
		}
		rn := strings.TrimSpace(repoName)
		rp := strings.TrimSpace(repoPath)
		if rn == "" && rp != "" {
			rn = filepath.Base(strings.TrimRight(rp, "/"))
		}
		if rn == "" {
			return
		}
		remoteURL := ""
		wsID := ""
		mirrorSlug, mirrorShort := normalizeMirrorRepoIdentity(rn, rp)
		if w, ok := wrByPath[strings.ToLower(rp)]; ok {
			if rn == "" {
				rn = w.Name
			}
			rp = remoteRepoProjectSlug(w)
			remoteURL = w.RemoteURL
			wsID = w.WorkstationID
		} else if mirrorSlug != "" && wrByPath[strings.ToLower(mirrorSlug)].ID != "" {
			w := wrByPath[strings.ToLower(mirrorSlug)]
			rn = w.Name
			rp = remoteRepoProjectSlug(w)
			remoteURL = w.RemoteURL
			wsID = w.WorkstationID
		} else if w, ok := wrByName[strings.ToLower(rn)]; ok {
			rn = w.Name
			if rp == "" || strings.Contains(rp, "repo-mirrors") {
				rp = remoteRepoProjectSlug(w)
			}
			remoteURL = w.RemoteURL
			wsID = w.WorkstationID
		} else if mirrorShort != "" && wrByName[strings.ToLower(mirrorShort)].ID != "" {
			w := wrByName[strings.ToLower(mirrorShort)]
			rn = w.Name
			rp = remoteRepoProjectSlug(w)
			remoteURL = w.RemoteURL
			wsID = w.WorkstationID
		} else if mirrorShort != "" && strings.Contains(rp, "repo-mirrors") {
			rn = mirrorShort
			rp = mirrorSlug
		}
		k := strings.ToLower(rn) + "|" + br
		if boundKey[k] {
			return
		}
		if _, cerr := store.CreateRepoBinding(ctx, domain.RepoBinding{
			ID:            uuid.NewString(),
			TaskID:        run.TaskID,
			WorkstationID: wsID,
			RepoName:      rn,
			RepoPath:      rp,
			BranchName:    br,
			RemoteURL:     remoteURL,
			CreatedAt:     now,
		}); cerr == nil {
			boundKey[k] = true
			branchesBound++
		}
	}

	for _, rt := range run.Contract.Repos {
		rn := strings.TrimSpace(rt.RepoName)
		rp := strings.TrimSpace(rt.RepoPath)
		if rt.WorkBranch != "" {
			bindOne(rn, rp, rt.WorkBranch)
		}
		for _, br := range rt.WorkBranches {
			bindOne(rn, rp, br)
		}
		for _, bres := range rt.BranchResults {
			bindOne(rn, rp, bres.Branch)
		}
	}
	if run.WorkBranch != "" {
		rn := ""
		rp := run.RepoPath
		if len(run.Contract.Repos) == 1 {
			rn = run.Contract.Repos[0].RepoName
			if run.Contract.Repos[0].RepoPath != "" {
				rp = run.Contract.Repos[0].RepoPath
			}
		}
		bindOne(rn, rp, run.WorkBranch)
	}

	return issuesLinked, branchesBound
}

// --- Loops 1 + 2 + 4: Full Auto-Link for a Single Task ---

// AutoLinkTask runs Loops 1 (backfill from AutoRuns), 2 (cross-repo identical
// feature-branch expansion, self-authored only), 4 (remote branch discovery by
// linked real issue keys, self-authored only), and self-authored MR discovery.
func remoteRepoProjectSlug(w domain.WorkspaceRepo) string {
	if p := strings.TrimSpace(w.RepoPath); p != "" {
		return p
	}
	return strings.TrimSpace(w.RelPath)
}

// AutoLinkTask 针对单个任务立即执行完整自动关联（手动触发模式，不跳过冷却 TTL）：
// 包含 AutoRun 回填（Loop 1）、跨仓同名特性分支扩散（Loop 2）、按真实工单号发现远端分支（Loop 4）、
// 远端工单/MR 状态刷新以及特性分支独占提交拉取（Loop 5），并在有变更时刷新进展草稿与确定性子任务。
func (s *Service) AutoLinkTask(ctx context.Context, taskID string) (AutoLinkTaskResult, error) {
	return s.autoLinkTask(ctx, taskID, false)
}

func (s *Service) autoLinkTask(ctx context.Context, taskID string, periodic bool) (AutoLinkTaskResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return AutoLinkTaskResult{}, err
	}
	authorAliases := cfg.Git.AuthorAliases
	task, err := store.GetTask(ctx, strings.TrimSpace(taskID))
	if err != nil {
		return AutoLinkTaskResult{}, err
	}

	res := AutoLinkTaskResult{TaskID: task.ID}

	// Loop 1: Backfill issues & branches from all AutoRuns belonging to this task
	runs, _ := store.ListAutoRuns(ctx, task.ID, "", 100)
	for _, r := range runs {
		if r.Status == "canceled" {
			continue
		}
		il, bb := s.syncAutoRunBacklinksToTask(ctx, r, true)
		res.AutoRunIssuesLinked += il
		res.AutoRunBranchesBound += bb
	}

	// Load current bindings, remote links, code-host connections, and remote_host repos
	bindings, _ := store.ListRepoBindings(ctx, task.ID)
	links, _ := store.ListRemoteLinks(ctx, task.ID)
	conns, _ := store.ListConnections(ctx, "code_host")
	connByID := map[string]domain.IntegrationConnection{}
	for _, c := range conns {
		if c.Enabled {
			connByID[c.ID] = c
		}
	}
	allWRs, _ := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})
	remoteRepos := make([]domain.WorkspaceRepo, 0)
	for _, w := range allWRs {
		if w.SourceMode == "remote_host" && w.ConnectionID != "" {
			if _, ok := connByID[w.ConnectionID]; ok {
				remoteRepos = append(remoteRepos, w)
			}
		}
	}

	boundSet := map[string]bool{}
	featureBranches := map[string]bool{}
	taskRepoHints := map[string]bool{}
	for _, rb := range bindings {
		rn := strings.ToLower(strings.TrimSpace(rb.RepoName))
		br := strings.TrimSpace(rb.BranchName)
		boundSet[rn+"|"+br] = true
		if rn != "" {
			taskRepoHints[rn] = true
		}
		if !isPublicOrBaseBranch(br, "", cfg.Git.BaseBranchPatterns...) {
			featureBranches[br] = true
		}
	}

	now := time.Now().UTC()
	bindRemoteBranch := func(w domain.WorkspaceRepo, brName string) bool {
		key := strings.ToLower(strings.TrimSpace(w.Name)) + "|" + brName
		if boundSet[key] {
			return false
		}
		if _, cerr := store.CreateRepoBinding(ctx, domain.RepoBinding{
			ID:            uuid.NewString(),
			TaskID:        task.ID,
			WorkstationID: w.WorkstationID,
			RepoName:      w.Name,
			RepoPath:      remoteRepoProjectSlug(w),
			BranchName:    brName,
			RemoteURL:     w.RemoteURL,
			CreatedAt:     now,
		}); cerr != nil {
			return false
		}
		boundSet[key] = true
		featureBranches[brName] = true
		return true
	}

	// 在本次任务关联周期内按连接 ID 复用 CodeHost 客户端，避免并发协程重复读取凭据库与重建 HTTP 连接池。
	var codeHostMu sync.Mutex
	codeHostCache := map[string]components.CodeHost{}
	getCodeHostClient := func(cCtx context.Context, conn domain.IntegrationConnection) (components.CodeHost, error) {
		codeHostMu.Lock()
		if cl, ok := codeHostCache[conn.ID]; ok {
			codeHostMu.Unlock()
			return cl, nil
		}
		codeHostMu.Unlock()
		cl, cerr := s.openCodeHost(cCtx, conn)
		if cerr != nil {
			return nil, cerr
		}
		codeHostMu.Lock()
		codeHostCache[conn.ID] = cl
		codeHostMu.Unlock()
		return cl, nil
	}

	// Loop 2: Expand identical non-public feature branch names across remote_host repos (self-authored only)
	if len(featureBranches) > 0 && len(remoteRepos) > 0 {
		brList := make([]string, 0, len(featureBranches))
		for br := range featureBranches {
			brList = append(brList, br)
		}
		sort.Strings(brList)

		type crossHit struct {
			repo   domain.WorkspaceRepo
			branch string
		}
		var hitsMu sync.Mutex
		var hits []crossHit
		sem := make(chan struct{}, 6)
		var wg sync.WaitGroup

		for _, br := range brList {
			if ctx.Err() != nil {
				break
			}
			for _, w := range remoteRepos {
				if ctx.Err() != nil {
					break
				}
				if boundSet[strings.ToLower(strings.TrimSpace(w.Name))+"|"+br] {
					continue
				}
				missKey := "loop2|" + strings.ToLower(w.ConnectionID+"|"+remoteRepoProjectSlug(w)+"|"+br)
				if periodic && s.isAutoLinkSettled(missKey, branchMissCooldownTTL) {
					continue
				}
				conn := connByID[w.ConnectionID]
				if conn.Kind != "code_host" || !conn.Enabled {
					continue
				}
				curUser, ok := s.resolveCodeHostCurrentUser(ctx, conn)
				if !ok {
					continue
				}
				brCopy, wCopy, connCopy, userCopy, missKeyCopy := br, w, conn, curUser, missKey
				wg.Add(1)
				sem <- struct{}{}
				go func() {
					defer wg.Done()
					defer func() { <-sem }()
					if ctx.Err() != nil {
						return
					}
					qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
					defer cancel()
					client, cerr := getCodeHostClient(qCtx, connCopy)
					if cerr != nil {
						return
					}
					branches, berr := client.QueryBranches(qCtx, remoteRepoProjectSlug(wCopy), components.BranchQueryOptions{
						Limit:  20,
						Sort:   "updated_desc",
						Search: brCopy,
					})
					if berr != nil {
						return
					}
					matchedAny := false
					for _, b := range branches {
						if b.Name != brCopy || isPublicOrBaseBranch(b.Name, wCopy.Branch, cfg.Git.BaseBranchPatterns...) {
							continue
						}
						if !matchesCodeHostIdentity(userCopy, connCopy.Username, authorAliases, b.AuthorEmail, b.AuthorName, b.CommitterEmail, b.CommitterName) {
							continue
						}
						matchedAny = true
						hitsMu.Lock()
						hits = append(hits, crossHit{repo: wCopy, branch: b.Name})
						hitsMu.Unlock()
					}
					if !matchedAny {
						s.markAutoLinkSettled(missKeyCopy)
					}
				}()
			}
		}
		wg.Wait()
		for _, h := range hits {
			if bindRemoteBranch(h.repo, h.branch) {
				res.CrossRepoBranches++
			}
		}
	}

	// Loop 4: Discover self-authored remote branches matching real linked issue keys (excluding *-000)
	realIssues := make([]string, 0)
	seenIssue := map[string]bool{}
	for _, l := range links {
		if l.RemoteKind != "issue" {
			continue
		}
		if periodic && strings.EqualFold(strings.TrimSpace(l.StateCategory), "done") && !l.SyncedAt.IsZero() && time.Since(l.SyncedAt) < terminalLinkRefreshTTL {
			continue
		}
		k := strings.ToUpper(strings.TrimSpace(l.RemoteKey))
		if k == "" || isPlaceholderIssueKey(k) || seenIssue[k] {
			continue
		}
		seenIssue[k] = true
		realIssues = append(realIssues, k)
	}
	if len(realIssues) > 0 && len(remoteRepos) > 0 {
		sort.Strings(realIssues)
		// Prioritize repos from task AutoScope.DefaultRepos, existing bindings, and AutoRuns
		scopedRepoNames := map[string]bool{}
		if task.AutoScope != nil {
			for _, dr := range task.AutoScope.DefaultRepos {
				if n := strings.ToLower(strings.TrimSpace(dr.RepoName)); n != "" {
					scopedRepoNames[n] = true
				}
				if p := strings.ToLower(strings.TrimSpace(dr.RepoPath)); p != "" {
					scopedRepoNames[p] = true
				}
			}
		}
		for n := range taskRepoHints {
			scopedRepoNames[n] = true
		}
		for _, r := range runs {
			for _, rt := range r.Contract.Repos {
				if n := strings.ToLower(strings.TrimSpace(rt.RepoName)); n != "" {
					scopedRepoNames[n] = true
				}
			}
		}
		candidateRepos := make([]domain.WorkspaceRepo, 0, len(remoteRepos))
		if len(scopedRepoNames) > 0 {
			for _, w := range remoteRepos {
				if scopedRepoNames[strings.ToLower(strings.TrimSpace(w.Name))] ||
					scopedRepoNames[strings.ToLower(remoteRepoProjectSlug(w))] {
					candidateRepos = append(candidateRepos, w)
				}
			}
		}
		if len(candidateRepos) == 0 {
			candidateRepos = remoteRepos
		}

		type issueBranchHit struct {
			repo   domain.WorkspaceRepo
			branch string
		}
		var (
			ihMu  sync.Mutex
			ihits []issueBranchHit
			ihWG  sync.WaitGroup
			ihSem = make(chan struct{}, 6)
		)
		for _, issueKey := range realIssues {
			if ctx.Err() != nil {
				break
			}
			for _, w := range candidateRepos {
				if ctx.Err() != nil {
					break
				}
				missKey := "loop4|" + strings.ToLower(w.ConnectionID+"|"+remoteRepoProjectSlug(w)+"|"+issueKey)
				if periodic && s.isAutoLinkSettled(missKey, branchMissCooldownTTL) {
					continue
				}
				conn := connByID[w.ConnectionID]
				if conn.Kind != "code_host" || !conn.Enabled {
					continue
				}
				curUser, ok := s.resolveCodeHostCurrentUser(ctx, conn)
				if !ok {
					continue
				}
				ikCopy, wCopy, connCopy, userCopy, missKeyCopy := issueKey, w, conn, curUser, missKey
				ihWG.Add(1)
				ihSem <- struct{}{}
				go func() {
					defer ihWG.Done()
					defer func() { <-ihSem }()
					if ctx.Err() != nil {
						return
					}
					qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
					defer cancel()
					client, cerr := getCodeHostClient(qCtx, connCopy)
					if cerr != nil {
						return
					}
					branches, berr := client.QueryBranches(qCtx, remoteRepoProjectSlug(wCopy), components.BranchQueryOptions{
						Limit:  30,
						Sort:   "updated_desc",
						Search: ikCopy,
					})
					if berr != nil {
						return
					}
					matchedAny := false
					for _, b := range branches {
						if isPublicOrBaseBranch(b.Name, wCopy.Branch, cfg.Git.BaseBranchPatterns...) {
							continue
						}
						if !branchContainsIssueKey(b.Name, ikCopy) {
							continue
						}
						if !matchesCodeHostIdentity(userCopy, connCopy.Username, authorAliases, b.AuthorEmail, b.AuthorName, b.CommitterEmail, b.CommitterName) {
							continue
						}
						matchedAny = true
						ihMu.Lock()
						ihits = append(ihits, issueBranchHit{repo: wCopy, branch: b.Name})
						ihMu.Unlock()
					}
					if !matchedAny {
						s.markAutoLinkSettled(missKeyCopy)
					}
				}()
			}
		}
		ihWG.Wait()
		for _, h := range ihits {
			if bindRemoteBranch(h.repo, h.branch) {
				res.IssueBranchesBound++
			}
		}
	}

	// Sync remote issue statuses & discover self-authored MRs for all bound feature branches
	syncRes, serr := s.syncTaskRemoteLinks(ctx, task.ID, true, periodic)
	if serr == nil {
		res.MRsDiscovered = syncRes.MRsDiscovered
		res.MRsUpdated = syncRes.MRsUpdated
		res.IssuesUpdated = syncRes.IssuesUpdated
		res.Warnings = append(res.Warnings, syncRes.Warnings...)
	}

	// Loop 5: Auto-bind exclusive self-authored commits from bound remote feature branches
	// (using MR commits first, falling back to three-dot Compare API against closest base branch)
	refreshedBindings, _ := store.ListRepoBindings(ctx, task.ID)
	boundCommits, upgradedCommits := s.syncTaskRemoteCommits(ctx, store, task, refreshedBindings, runs, connByID, remoteRepos, authorAliases, getCodeHostClient, periodic)
	res.RemoteCommitsBound = boundCommits
	res.RemoteCommitsUpgraded = upgradedCommits

	if res.RemoteCommitsBound > 0 || res.MRsDiscovered > 0 || res.MRsUpdated > 0 || res.IssuesUpdated > 0 ||
		res.AutoRunIssuesLinked > 0 || res.AutoRunBranchesBound > 0 || res.CrossRepoBranches > 0 || res.IssueBranchesBound > 0 {
		s.RefreshTaskAutoProgressDraft(ctx, task.ID)
	}
	_, _ = s.SyncTaskDeterministicSubtasks(ctx, task.ID)

	return res, nil
}

func extractMRIID(mrRef string) int {
	s := strings.TrimSpace(mrRef)
	idx := strings.LastIndexAny(s, "!#")
	if idx >= 0 {
		s = s[idx+1:]
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

func (s *Service) syncTaskRemoteCommits(
	ctx context.Context,
	store *storage.Store,
	task domain.Task,
	bindings []domain.RepoBinding,
	runs []domain.AutoRun,
	connByID map[string]domain.IntegrationConnection,
	remoteRepos []domain.WorkspaceRepo,
	authorAliases []string,
	getCodeHostClient func(context.Context, domain.IntegrationConnection) (components.CodeHost, error),
	periodic bool,
) (boundCount, upgradedCount int) {
	if len(remoteRepos) == 0 && len(connByID) == 0 {
		return 0, 0
	}

	// Build repo lookup maps
	wrByName := map[string]domain.WorkspaceRepo{}
	wrBySlug := map[string]domain.WorkspaceRepo{}
	for _, w := range remoteRepos {
		if n := strings.ToLower(strings.TrimSpace(w.Name)); n != "" {
			wrByName[n] = w
		}
		if slug := strings.ToLower(remoteRepoProjectSlug(w)); slug != "" {
			wrBySlug[slug] = w
		}
	}

	// Build known base-branch hints per repo from AutoRuns, AutoScope, and bound public branches
	baseHintsByRepo := map[string][]string{}
	addBaseHint := func(repoKey, base string) {
		rk := strings.ToLower(strings.TrimSpace(repoKey))
		b := strings.TrimSpace(base)
		if rk == "" || b == "" || strings.EqualFold(b, "HEAD") {
			return
		}
		for _, ex := range baseHintsByRepo[rk] {
			if ex == b {
				return
			}
		}
		baseHintsByRepo[rk] = append(baseHintsByRepo[rk], b)
	}
	for _, r := range runs {
		for _, rt := range r.Contract.Repos {
			if rt.BaseBranch != "" {
				addBaseHint(rt.RepoName, rt.BaseBranch)
				addBaseHint(rt.RepoPath, rt.BaseBranch)
			}
		}
		if r.BaseBranch != "" && r.RepoPath != "" {
			addBaseHint(filepath.Base(strings.TrimRight(r.RepoPath, "/")), r.BaseBranch)
		}
	}
	if task.AutoScope != nil {
		for _, dr := range task.AutoScope.DefaultRepos {
			if dr.BaseBranch != "" {
				addBaseHint(dr.RepoName, dr.BaseBranch)
				addBaseHint(dr.RepoPath, dr.BaseBranch)
			}
		}
	}
	basePatterns := s.Config().Git.BaseBranchPatterns
	for _, rb := range bindings {
		if isPublicOrBaseBranch(rb.BranchName, "", basePatterns...) {
			addBaseHint(rb.RepoName, rb.BranchName)
			addBaseHint(rb.RepoPath, rb.BranchName)
		}
	}

	// Existing commits on this task indexed by lowercase SHA to prevent cross-repo_name duplicates
	existingCommits, _ := store.ListCommitLinks(ctx, task.ID, true)
	existingBySHA := map[string]domain.CommitLink{}
	for _, c := range existingCommits {
		sha := strings.ToLower(strings.TrimSpace(c.SHA))
		if sha == "" {
			continue
		}
		if prev, ok := existingBySHA[sha]; ok && prev.Source != "auto_runner" {
			continue
		}
		existingBySHA[sha] = c
	}

	now := time.Now().UTC()
	seenBranch := map[string]bool{}

	for _, rb := range bindings {
		br := strings.TrimSpace(rb.BranchName)
		if br == "" || isPublicOrBaseBranch(br, "", basePatterns...) {
			continue
		}
		var matchedRepo domain.WorkspaceRepo
		var foundRepo bool
		if w, ok := wrBySlug[strings.ToLower(strings.TrimSpace(rb.RepoPath))]; ok {
			matchedRepo, foundRepo = w, true
		} else if w, ok := wrByName[strings.ToLower(strings.TrimSpace(rb.RepoName))]; ok {
			matchedRepo, foundRepo = w, true
		}
		if !foundRepo {
			continue
		}
		conn, ok := connByID[matchedRepo.ConnectionID]
		if !ok || !conn.Enabled {
			continue
		}
		projSlug := remoteRepoProjectSlug(matchedRepo)
		if projSlug == "" {
			continue
		}
		branchKey := strings.ToLower(conn.ID + "|" + projSlug + "|" + br)
		if seenBranch[branchKey] {
			continue
		}
		seenBranch[branchKey] = true

		commitSettledKey := "loop5|" + task.ID + "|" + branchKey
		if periodic && s.isAutoLinkSettled(commitSettledKey, terminalBranchCommitCooldownTTL) {
			continue
		}

		curUser, hasUser := s.resolveCodeHostCurrentUser(ctx, conn)
		if !hasUser {
			continue
		}

		// Collect candidate exclusive commits for this feature branch
		var commits []components.RemoteCommit
		seenSHA := map[string]bool{}
		appendCommits := func(list []components.RemoteCommit) {
			for _, cm := range list {
				sha := strings.ToLower(strings.TrimSpace(cm.SHA))
				if sha == "" || seenSHA[sha] {
					continue
				}
				seenSHA[sha] = true
				commits = append(commits, cm)
			}
		}

		// 优先级 A：优先读取该源分支关联的本人 MR/PR 精确提交列表（驱动支持时最准确，无基线分支歧义）。
		// 若该分支下所有本人 MR 均已进入 merged/closed 终态，则写入终态冷却键避免周期重复拉取。
		allMRsTerminal := false
		{
			gCtx, gCancel := context.WithTimeout(ctx, 12*time.Second)
			client, cerr := getCodeHostClient(gCtx, conn)
			if cerr == nil {
				if mrCommitLister, ok := client.(components.MergeRequestCommitLister); ok {
					mrs, merr := client.ListMergeRequestsByBranch(gCtx, projSlug, br)
					if merr == nil && len(mrs) > 0 {
						terminalCount := 0
						selfMRCount := 0
						for _, mr := range mrs {
							if tb := strings.TrimSpace(mr.TargetBranch); tb != "" {
								addBaseHint(matchedRepo.Name, tb)
								addBaseHint(projSlug, tb)
							}
							if strings.TrimSpace(mr.AuthorUsername) != "" || strings.TrimSpace(mr.AuthorName) != "" {
								if !matchesCodeHostIdentity(curUser, conn.Username, authorAliases, mr.AuthorUsername, mr.AuthorName) {
									continue
								}
							}
							selfMRCount++
							stLow := strings.ToLower(strings.TrimSpace(mr.State))
							if stLow == "merged" || stLow == "closed" {
								terminalCount++
							}
							if iid := extractMRIID(mr.ID); iid > 0 {
								if mrCommits, cmErr := mrCommitLister.ListMergeRequestCommits(gCtx, projSlug, iid); cmErr == nil {
									appendCommits(mrCommits)
								}
							}
						}
						if selfMRCount > 0 && terminalCount == selfMRCount {
							allMRsTerminal = true
						}
					}
				}
			}
			gCancel()
		}
		if allMRsTerminal {
			s.markAutoLinkSettled(commitSettledKey)
		}

		// 优先级 B：尚无 MR 的分支退化为三点 Compare API，按显式基线提示 -> 仓库默认分支 -> master/main 顺序寻找最近分叉点。
		if len(commits) == 0 {
			bases := make([]string, 0, 6)
			seenBase := map[string]bool{}
			addBase := func(b string) {
				b = strings.TrimSpace(b)
				if b == "" || b == br || seenBase[b] {
					return
				}
				seenBase[b] = true
				bases = append(bases, b)
			}
			for _, b := range baseHintsByRepo[strings.ToLower(matchedRepo.Name)] {
				addBase(b)
			}
			for _, b := range baseHintsByRepo[strings.ToLower(projSlug)] {
				addBase(b)
			}
			addBase(matchedRepo.DefaultBranch)
			addBase(matchedRepo.Branch)
			addBase("master")
			addBase("main")

			var bestCompare []components.RemoteCommit
			for _, baseRef := range bases {
				cCtx, cCancel := context.WithTimeout(ctx, 8*time.Second)
				var cmpCommits []components.RemoteCommit
				var cmpErr error
				if client, cerr := getCodeHostClient(cCtx, conn); cerr == nil {
					cmpCommits, cmpErr = client.CompareBranchCommits(cCtx, projSlug, baseRef, br)
				} else {
					cmpErr = cerr
				}
				cCancel()
				if cmpErr != nil || len(cmpCommits) == 0 {
					continue
				}
				// 超过 50 条提交视为比对到了无关/过旧基线分支，直接丢弃以防误拉大量历史提交。
				if len(cmpCommits) > 50 {
					continue
				}
				if len(bestCompare) == 0 || len(cmpCommits) < len(bestCompare) {
					bestCompare = cmpCommits
				}
				// 对高优先级显式基线提示，差异 <= 10 条即可认定命中真实分叉点并提前终止探测。
				if len(bestCompare) <= 10 {
					break
				}
			}
			appendCommits(bestCompare)
		}

		// Filter strictly to self-authored commits and persist / upgrade placeholder auto_runner rows
		sourceTag := conn.Driver + "_remote"
		for _, cm := range commits {
			if !matchesCodeHostIdentity(curUser, conn.Username, authorAliases, cm.Author, cm.AuthorEmail) {
				continue
			}
			shaKey := strings.ToLower(strings.TrimSpace(cm.SHA))
			if existing, exists := existingBySHA[shaKey]; exists {
				if existing.Source == "auto_runner" && strings.TrimSpace(cm.Title) != "" {
					if uerr := store.UpdateCommitLinkMetadata(ctx, existing.ID, br, strings.TrimSpace(cm.Title), strings.TrimSpace(cm.Author), cm.CommittedAt, sourceTag); uerr == nil {
						existing.Title = strings.TrimSpace(cm.Title)
						existing.Author = strings.TrimSpace(cm.Author)
						existing.Source = sourceTag
						existingBySHA[shaKey] = existing
						upgradedCount++
					}
				}
				continue
			}
			created, cerr := store.CreateCommitLink(ctx, domain.CommitLink{
				ID:          uuid.NewString(),
				TaskID:      task.ID,
				RepoName:    matchedRepo.Name,
				BranchName:  br,
				SHA:         strings.TrimSpace(cm.SHA),
				Title:       strings.TrimSpace(cm.Title),
				Author:      strings.TrimSpace(cm.Author),
				CommittedAt: cm.CommittedAt,
				Source:      sourceTag,
				CreatedAt:   now,
			})
			if cerr == nil {
				existingBySHA[shaKey] = created
				boundCount++
			}
		}
	}

	// 优先级 C：直接从任务已关联的 MR/PR 反查提交，兜底覆盖「合并后源分支已被删除」的历史 MR。
	if remoteLinks, lerr := store.ListRemoteLinks(ctx, task.ID); lerr == nil {
		for _, rl := range remoteLinks {
			if !isMergeRequestKind(rl.RemoteKind) {
				continue
			}
			projSlug, mrRef := parseMRProjectAndRef(rl.RemoteKey)
			iid := extractMRIID(mrRef)
			if iid <= 0 {
				continue
			}
			var matchedRepo domain.WorkspaceRepo
			foundRepo := false
			if projSlug != "" {
				if w, ok := wrBySlug[strings.ToLower(projSlug)]; ok {
					matchedRepo, foundRepo = w, true
				} else if w, ok := wrByName[strings.ToLower(filepath.Base(projSlug))]; ok {
					matchedRepo, foundRepo = w, true
					if s2 := remoteRepoProjectSlug(w); s2 != "" {
						projSlug = s2
					}
				}
			}
			conn, ok := connByID[rl.ConnectionID]
			if (!ok || !conn.Enabled) && foundRepo {
				conn, ok = connByID[matchedRepo.ConnectionID]
			}
			if !ok || !conn.Enabled || projSlug == "" {
				continue
			}
			mrSettledKey := fmt.Sprintf("loop5mr|%s|%s|%s|%d", task.ID, strings.ToLower(conn.ID), strings.ToLower(projSlug), iid)
			if periodic && s.isAutoLinkSettled(mrSettledKey, terminalBranchCommitCooldownTTL) {
				continue
			}
			curUser, hasUser := s.resolveCodeHostCurrentUser(ctx, conn)
			if !hasUser {
				continue
			}
			mCtx, mCancel := context.WithTimeout(ctx, 10*time.Second)
			client, cerr := getCodeHostClient(mCtx, conn)
			var mrCommits []components.RemoteCommit
			if cerr == nil {
				if mrCommitLister, ok := client.(components.MergeRequestCommitLister); ok {
					if list, cmErr := mrCommitLister.ListMergeRequestCommits(mCtx, projSlug, iid); cmErr == nil {
						mrCommits = list
					}
				}
			}
			mCancel()
			repoName := matchedRepo.Name
			if repoName == "" {
				repoName = filepath.Base(projSlug)
			}
			sourceTag := conn.Driver + "_remote"
			for _, cm := range mrCommits {
				if !matchesCodeHostIdentity(curUser, conn.Username, authorAliases, cm.Author, cm.AuthorEmail) {
					continue
				}
				shaKey := strings.ToLower(strings.TrimSpace(cm.SHA))
				if shaKey == "" {
					continue
				}
				if existing, exists := existingBySHA[shaKey]; exists {
					if existing.Source == "auto_runner" && strings.TrimSpace(cm.Title) != "" {
						if uerr := store.UpdateCommitLinkMetadata(ctx, existing.ID, existing.BranchName, strings.TrimSpace(cm.Title), strings.TrimSpace(cm.Author), cm.CommittedAt, sourceTag); uerr == nil {
							existing.Title = strings.TrimSpace(cm.Title)
							existing.Author = strings.TrimSpace(cm.Author)
							existing.Source = sourceTag
							existingBySHA[shaKey] = existing
							upgradedCount++
						}
					}
					continue
				}
				created, cerr := store.CreateCommitLink(ctx, domain.CommitLink{
					ID:          uuid.NewString(),
					TaskID:      task.ID,
					RepoName:    repoName,
					BranchName:  rl.RemoteKey,
					SHA:         strings.TrimSpace(cm.SHA),
					Title:       strings.TrimSpace(cm.Title),
					Author:      strings.TrimSpace(cm.Author),
					CommittedAt: cm.CommittedAt,
					Source:      sourceTag,
					CreatedAt:   now,
				})
				if cerr == nil {
					existingBySHA[shaKey] = created
					boundCount++
				}
			}
			stLow := strings.ToLower(strings.TrimSpace(rl.RemoteState))
			if stLow == "merged" || stLow == "closed" {
				s.markAutoLinkSettled(mrSettledKey)
			}
		}
	}

	return boundCount, upgradedCount
}

// --- Loop 3: Jira Auto-Triage by Per-Task AutoScope ---

func (s *Service) runJiraAutoTriage(ctx context.Context, activeTasks []domain.Task, pausedTaskIDs map[string]bool) (triaged, confirmStaged, autoEnqueued int, warnings []string) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return 0, 0, 0, nil
	}
	var scopedTasks []domain.Task
	for _, t := range activeTasks {
		if t.AutoScope != nil && t.AutoScope.Enabled &&
			(len(t.AutoScope.IssuePrefixes) > 0 || len(t.AutoScope.TitleKeywords) > 0) {
			scopedTasks = append(scopedTasks, t)
		}
	}
	if len(scopedTasks) == 0 {
		return 0, 0, 0, nil
	}

	issueConns, err := store.ListConnections(ctx, "issue_tracker")
	if err != nil || len(issueConns) == 0 {
		return 0, 0, 0, nil
	}

	// Build global set of issues already linked to active tasks (avoid duplicate triage)
	allLinks, _ := store.ListAllRemoteLinks(ctx)
	linkedIssuesByTask := map[string]map[string]bool{}
	anyActiveIssueLinked := map[string]bool{}
	activeTaskIDSet := map[string]bool{}
	for _, t := range activeTasks {
		activeTaskIDSet[t.ID] = true
	}
	for _, l := range allLinks {
		if l.RemoteKind != "issue" {
			continue
		}
		k := strings.ToUpper(strings.TrimSpace(l.RemoteKey))
		if k == "" {
			continue
		}
		if linkedIssuesByTask[l.TaskID] == nil {
			linkedIssuesByTask[l.TaskID] = map[string]bool{}
		}
		linkedIssuesByTask[l.TaskID][k] = true
		if activeTaskIDSet[l.TaskID] || pausedTaskIDs[l.TaskID] {
			anyActiveIssueLinked[k] = true
		}
	}

	now := time.Now().UTC()
	for _, conn := range issueConns {
		if !conn.Enabled {
			continue
		}
		qCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		tracker, cerr := s.buildIssueTracker(conn)
		if cerr != nil {
			cancel()
			warnings = append(warnings, fmt.Sprintf("工单系统 %s 初始化失败: %v", conn.Name, cerr))
			continue
		}
		items, serr := tracker.SearchIssues(qCtx, components.IssueQuery{
			Assignee:    "me",
			ExcludeDone: true,
		})
		cancel()
		if serr != nil {
			warnings = append(warnings, fmt.Sprintf("工单系统 %s 拉取本人未关闭工单失败: %v", conn.Name, serr))
			continue
		}

		for _, item := range items {
			key := strings.ToUpper(strings.TrimSpace(item.Key))
			if key == "" || isPlaceholderIssueKey(key) || anyActiveIssueLinked[key] {
				continue
			}
			// Find first matching active scoped task
			var matched *domain.Task
			for i := range scopedTasks {
				if matchesTaskAutoScope(scopedTasks[i].AutoScope, key, item.Title) {
					matched = &scopedTasks[i]
					break
				}
			}
			if matched == nil {
				continue
			}
			if linkedIssuesByTask[matched.ID] != nil && linkedIssuesByTask[matched.ID][key] {
				continue
			}

			// 1. Always bind issue into matched parent task's remote_links
			if _, uerr := store.UpsertRemoteLink(ctx, domain.RemoteLink{
				ID:            uuid.NewString(),
				TaskID:        matched.ID,
				ConnectionID:  conn.ID,
				RemoteKind:    "issue",
				RemoteKey:     key,
				Title:         strings.TrimSpace(item.Title),
				RemoteState:   strings.TrimSpace(item.Status),
				StateCategory: strings.TrimSpace(item.StatusCategory),
				WebURL:        strings.TrimSpace(item.WebURL),
				SyncedAt:      now,
				CreatedAt:     now,
			}); uerr != nil {
				continue
			}
			if linkedIssuesByTask[matched.ID] == nil {
				linkedIssuesByTask[matched.ID] = map[string]bool{}
			}
			linkedIssuesByTask[matched.ID][key] = true
			anyActiveIssueLinked[key] = true
			triaged++

			mode := strings.ToLower(strings.TrimSpace(matched.AutoScope.ActionMode))
			if mode == "" || mode == "link_only" {
				continue
			}

			// Guard against duplicate AutoRun for the same (task, issue)
			if s.hasExistingRunForIssue(ctx, store, matched.ID, key) {
				continue
			}
			enqIn := s.buildAutoEnqueueInputFromScope(*matched, conn.ID, item)

			switch mode {
			case "auto_enqueue":
				if _, eerr := s.EnqueueAutoRun(ctx, enqIn); eerr == nil {
					autoEnqueued++
					s.enqueueRunnerBotMessage(
						ctx,
						cfg,
						fmt.Sprintf("新工单自动归组并已入队 · %s", key),
						fmt.Sprintf(
							"### 新工单自动归组并已入队\n\n- **工单**：[%s](%s) %s\n- **归属父任务**：%s\n- **模板**：`%s`\n- **状态**：已按父任务「命中即自动入队」规则自动加入执行队列。",
							key, item.WebURL, strings.TrimSpace(item.Title), matched.Title, enqIn.TemplateID,
						),
						fmt.Sprintf("auto-triage:enqueue:%s:%s", matched.ID, key),
					)
				} else {
					warnings = append(warnings, fmt.Sprintf("工单 %s 自动入队失败: %v", key, eerr))
				}

			case "confirm_bot":
				if staged, serr := s.stageAutoTriageBotConfirmation(ctx, store, cfg, *matched, item, enqIn); serr == nil && staged {
					confirmStaged++
				} else if serr != nil {
					warnings = append(warnings, fmt.Sprintf("工单 %s 机器人确认推送失败: %v", key, serr))
				}
			}
		}
	}

	return triaged, confirmStaged, autoEnqueued, warnings
}

func (s *Service) hasExistingRunForIssue(ctx context.Context, store *storage.Store, taskID, issueKey string) bool {
	runs, err := store.ListAutoRuns(ctx, taskID, "", 100)
	if err != nil {
		return false
	}
	want := strings.ToUpper(strings.TrimSpace(issueKey))
	for _, r := range runs {
		if r.Status == "canceled" {
			continue
		}
		for _, ir := range r.Contract.IssueRefs {
			if strings.ToUpper(strings.TrimSpace(ir.Key)) == want {
				return true
			}
		}
	}
	return false
}

func (s *Service) buildAutoEnqueueInputFromScope(task domain.Task, connID string, item components.IssueItem) EnqueueAutoRunInput {
	scope := task.AutoScope
	tplID := "bugfix"
	if scope != nil && strings.TrimSpace(scope.DefaultTemplateID) != "" {
		tplID = strings.TrimSpace(scope.DefaultTemplateID)
	}
	runnerID := ""
	if scope != nil {
		runnerID = strings.TrimSpace(scope.DefaultRunnerID)
	}
	var repos []domain.RunRepoTarget
	if scope != nil && len(scope.DefaultRepos) > 0 {
		repos = append([]domain.RunRepoTarget(nil), scope.DefaultRepos...)
	}
	extraCtx := ""
	if scope != nil {
		extraCtx = strings.TrimSpace(scope.ExtraContext)
	}
	key := strings.ToUpper(strings.TrimSpace(item.Key))
	return EnqueueAutoRunInput{
		TaskID:         task.ID,
		TemplateID:     tplID,
		RunnerID:       runnerID,
		ScheduleMode:   "immediate",
		DeliveryPolicy: "local_commit_only",
		Contract: domain.RunContract{
			Goal:          fmt.Sprintf("[%s] %s", key, strings.TrimSpace(item.Title)),
			Description:   extraCtx,
			Repos:         repos,
			WorkspaceMode: "worktree",
			IssueRefs: []domain.RunIssueRef{{
				ConnectionID: connID,
				Key:          key,
				Title:        strings.TrimSpace(item.Title),
				WebURL:       strings.TrimSpace(item.WebURL),
			}},
		},
	}
}

func (s *Service) stageAutoTriageBotConfirmation(
	ctx context.Context,
	store *storage.Store,
	cfg config.Config,
	task domain.Task,
	item components.IssueItem,
	enqIn EnqueueAutoRunInput,
) (bool, error) {
	bots, err := store.ListBotInstances(ctx)
	if err != nil {
		return false, err
	}
	var targetBot *domain.BotInstance
	for i := range bots {
		b := bots[i]
		if !b.Enabled || !canBotWriteTools(b) {
			continue
		}
		if botHasAnyRole(b, "task_entry", "all") {
			targetBot = &b
			break
		}
		if targetBot == nil {
			targetBot = &b
		}
	}
	if targetBot == nil {
		return false, nil
	}

	key := strings.ToUpper(strings.TrimSpace(item.Key))
	// Avoid duplicating a still-pending confirmation for the same (task, issue)
	existing, _ := store.ListBotPendingActions(ctx, targetBot.ID, proactiveBotSenderKey, "pending", 50)
	for _, pa := range existing {
		if pa.ActionType == "auto_enqueue_issue" && strings.Contains(strings.ToUpper(pa.TargetSummary), key) {
			return false, nil
		}
	}

	repoDesc := "按任务绑定仓库"
	if len(enqIn.Contract.Repos) > 0 {
		parts := make([]string, 0, len(enqIn.Contract.Repos))
		for _, r := range enqIn.Contract.Repos {
			if r.BaseBranch != "" {
				parts = append(parts, fmt.Sprintf("`%s@%s`", r.RepoName, r.BaseBranch))
			} else {
				parts = append(parts, fmt.Sprintf("`%s`", r.RepoName))
			}
		}
		repoDesc = strings.Join(parts, "、")
	}

	now := time.Now().UTC()
	payload := autoEnqueueIssuePayload{
		TaskID:      task.ID,
		TaskTitle:   task.Title,
		IssueKey:    key,
		IssueTitle:  strings.TrimSpace(item.Title),
		EnqueueSpec: enqIn,
	}
	rawPayloadBytes, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}
	rawPayload := string(rawPayloadBytes)
	summary := fmt.Sprintf("派发工单 %s（%s）→ %s", key, truncateRunes(strings.TrimSpace(item.Title), 40), task.Title)
	act, err := store.CreateBotPendingAction(ctx, domain.BotPendingAction{
		BotID:         targetBot.ID,
		SenderID:      proactiveBotSenderKey,
		ActionType:    "auto_enqueue_issue",
		TargetSummary: summary,
		PayloadJSON:   rawPayload,
		PreviewMD:     summary,
		Status:        "pending",
		ExpiresAt:     now.Add(proactiveActionTTL),
		CreatedAt:     now,
	})
	if err != nil {
		return false, err
	}

	msgMD := fmt.Sprintf(
		"### 发现新工单并已自动归组（待确认启动）\n\n"+
			"- **确认编号**：`%s`（24 小时内有效）\n"+
			"- **外部工单**：[%s](%s) %s\n"+
			"- **自动归属任务**：%s\n"+
			"- **预设模板**：`%s`\n"+
			"- **预设仓库**：%s\n\n"+
			"回复 **`确认 %s`** 或 **`/confirm %s`** 立即加入自动执行队列；回复 **`取消 %s`** 仅保留工单绑定不执行。",
		act.ShortCode,
		key, item.WebURL, strings.TrimSpace(item.Title),
		task.Title,
		enqIn.TemplateID,
		repoDesc,
		act.ShortCode, act.ShortCode, act.ShortCode,
	)
	s.enqueueRunnerBotMessage(
		ctx,
		cfg,
		fmt.Sprintf("新工单自动归组待确认 · %s [%s]", key, act.ShortCode),
		msgMD,
		fmt.Sprintf("auto-triage:confirm:%s:%s", task.ID, key),
	)
	return true, nil
}

// RunAutoLinkCycle 以非重入方式对所有非完成、未归档的活跃任务执行完整后台自动关联周期
// （Loop 3 工单分流 -> 并发 Loop 1/2/4/5 任务级同步 -> Loop 6 外部编排记录同步）。
// 若上一个周期仍在运行，会直接返回空结果而不排队堆积。
func (s *Service) RunAutoLinkCycle(ctx context.Context) (AutoLinkCycleResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return AutoLinkCycleResult{}, err
	}

	// 非阻塞防重入：同一时刻仅允许一个全量自动关联周期运行，避免慢网络导致定时任务重叠雪崩。
	s.autoLinkMu.Lock()
	if s.autoLinkRunning {
		s.autoLinkMu.Unlock()
		return AutoLinkCycleResult{}, nil
	}
	s.autoLinkRunning = true
	s.autoLinkMu.Unlock()
	defer func() {
		s.autoLinkMu.Lock()
		s.autoLinkRunning = false
		s.autoLinkMu.Unlock()
	}()

	allTasks, err := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	if err != nil {
		return AutoLinkCycleResult{}, err
	}
	activeTasks := make([]domain.Task, 0, len(allTasks))
	pausedTaskIDs := map[string]bool{}
	for _, t := range allTasks {
		cat := cfg.StatusCategory(t.Status)
		if cat == "done" {
			continue
		}
		if cat == "paused" {
			pausedTaskIDs[t.ID] = true
			continue
		}
		activeTasks = append(activeTasks, t)
	}

	startedAt := time.Now()
	out := AutoLinkCycleResult{TasksScanned: len(activeTasks)}

	// 先执行 Loop 3 工单分流，使新归组的外部工单能在本轮立即被后续 Loop 4 用于远端分支发现。
	// 已绑定到搁置（paused）任务的工单保留在去重集合中，避免被误分流到其他活跃任务。
	triaged, staged, enqueued, twarns := s.runJiraAutoTriage(ctx, activeTasks, pausedTaskIDs)
	out.JiraIssuesTriaged = triaged
	out.BotConfirmStaged = staged
	out.AutoRunsEnqueued = enqueued
	out.Warnings = append(out.Warnings, twarns...)

	// Loops 1, 2, 4, 5 per active task with bounded concurrency (4 tasks in parallel)
	var (
		outMu  sync.Mutex
		taskWG sync.WaitGroup
		tSem   = make(chan struct{}, 4)
	)
	for _, t := range activeTasks {
		if ctx.Err() != nil {
			break
		}
		tCopy := t
		taskWG.Add(1)
		tSem <- struct{}{}
		go func() {
			defer taskWG.Done()
			defer func() { <-tSem }()
			if ctx.Err() != nil {
				return
			}
			tr, terr := s.autoLinkTask(ctx, tCopy.ID, true)
			outMu.Lock()
			defer outMu.Unlock()
			if terr != nil {
				out.Warnings = append(out.Warnings, fmt.Sprintf("任务 %s 自动关联失败: %v", tCopy.Title, terr))
				return
			}
			out.AutoRunIssuesLinked += tr.AutoRunIssuesLinked
			out.AutoRunBranchesBound += tr.AutoRunBranchesBound
			out.CrossRepoBranches += tr.CrossRepoBranches
			out.IssueBranchesBound += tr.IssueBranchesBound
			out.RemoteCommitsBound += tr.RemoteCommitsBound
			out.RemoteCommitsUpgraded += tr.RemoteCommitsUpgraded
			out.MRsDiscovered += tr.MRsDiscovered
			out.Warnings = append(out.Warnings, tr.Warnings...)
		}()
	}
	taskWG.Wait()

	// Loop 6: Sync external agent orchestrator runs (e.g. Multica) if any connections are enabled.
	if ctx.Err() == nil {
		if extRes, extErr := s.SyncExternalRuns(ctx, ""); extErr != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("外部执行记录同步失败: %v", extErr))
		} else if len(extRes.Errors) > 0 {
			out.Warnings = append(out.Warnings, extRes.Errors...)
		}
	}

	log.Printf(
		"[auto_link] elapsed=%s truncated=%v scanned=%d jira_triaged=%d bot_confirm=%d auto_enqueued=%d ar_issues=%d ar_branches=%d cross_repo=%d issue_branches=%d commits=%d(upgraded=%d) mrs=%d",
		time.Since(startedAt).Round(time.Millisecond), ctx.Err() != nil,
		out.TasksScanned, out.JiraIssuesTriaged, out.BotConfirmStaged, out.AutoRunsEnqueued,
		out.AutoRunIssuesLinked, out.AutoRunBranchesBound, out.CrossRepoBranches,
		out.IssueBranchesBound, out.RemoteCommitsBound, out.RemoteCommitsUpgraded, out.MRsDiscovered,
	)
	return out, nil
}

// Keep unused unicode import out of trouble by using helper if needed
var _ = unicode.IsLetter
