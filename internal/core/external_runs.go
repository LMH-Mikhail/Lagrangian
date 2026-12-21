package core

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

func (s *Service) buildOrchestrator(conn domain.IntegrationConnection) (components.AgentOrchestrator, error) {
	spec, ok := components.GetOrchestratorDriver(conn.Driver)
	if !ok {
		return nil, fmt.Errorf("不支持的外部编排平台驱动 %q", conn.Driver)
	}
	sec, _ := s.resolveSecret(conn.SecretRef)
	if strings.TrimSpace(sec) == "" {
		return nil, fmt.Errorf("连接 %s 缺少凭据", conn.Name)
	}
	return spec.NewClient(components.DriverConfig{
		ID:       conn.ID,
		Name:     conn.Name,
		BaseURL:  conn.BaseURL,
		AuthType: conn.AuthType,
		Username: conn.Username,
		Secret:   sec,
		Options:  conn.Options,
	}), nil
}

func parseCSVOption(opts map[string]string, key string) []string {
	if opts == nil {
		return nil
	}
	raw := strings.TrimSpace(opts[key])
	if raw == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '\n'
	})
	var out []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func parseBoolOption(opts map[string]string, key string, fallback bool) bool {
	if opts == nil {
		return fallback
	}
	raw, ok := opts[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func parseExternalRunSyncOptions(conn domain.IntegrationConnection) components.ExternalRunSyncOptions {
	windowDays := 14
	if conn.Options != nil {
		if v, err := strconv.Atoi(strings.TrimSpace(conn.Options["sync_window_days"])); err == nil && v > 0 && v <= 180 {
			windowDays = v
		}
	}
	appURL := ""
	if conn.Options != nil {
		appURL = strings.TrimSpace(conn.Options["app_url"])
	}
	return components.ExternalRunSyncOptions{
		AppURL:           appURL,
		Workspaces:       parseCSVOption(conn.Options, "workspaces"),
		SyncCreatedByMe:  parseBoolOption(conn.Options, "sync_created_by_me", true),
		SyncAssignedToMe: parseBoolOption(conn.Options, "sync_assigned_to_me", true),
		AgentFilter:      parseCSVOption(conn.Options, "agent_filter"),
		ProjectFilter:    parseCSVOption(conn.Options, "project_filter"),
		AutopilotFilter:  parseCSVOption(conn.Options, "autopilot_filter"),
		WindowDays:       windowDays,
		MaxIssuesPerWS:   120,
	}
}

func (s *Service) ListExternalRuns(ctx context.Context, filter storage.ExternalRunFilter) ([]domain.ExternalRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListExternalRuns(ctx, filter)
}

func (s *Service) LinkExternalRunTask(ctx context.Context, runID, taskID string) (domain.ExternalRun, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ExternalRun{}, err
	}
	runID = strings.TrimSpace(runID)
	taskID = strings.TrimSpace(taskID)
	if runID == "" {
		return domain.ExternalRun{}, fmt.Errorf("%w: 执行记录 ID 不能为空", ErrValidation)
	}
	if taskID != "" {
		if _, err := store.GetTask(ctx, taskID); err != nil {
			return domain.ExternalRun{}, err
		}
	}
	return store.LinkExternalRunTask(ctx, runID, taskID, "manual")
}

// SyncExternalRuns pulls runs from either a single agent_orchestrator connection
// (when connectionID is set) or all enabled agent_orchestrator connections.
func (s *Service) SyncExternalRuns(ctx context.Context, connectionID string) (domain.ExternalRunSyncResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ExternalRunSyncResult{}, err
	}

	var conns []domain.IntegrationConnection
	if cid := strings.TrimSpace(connectionID); cid != "" {
		c, err := store.GetConnection(ctx, cid)
		if err != nil {
			return domain.ExternalRunSyncResult{}, err
		}
		if c.Kind != "agent_orchestrator" {
			return domain.ExternalRunSyncResult{}, fmt.Errorf("%w: 连接 %s 不是外部编排平台", ErrValidation, c.Name)
		}
		conns = []domain.IntegrationConnection{c}
	} else {
		all, err := store.ListConnections(ctx, "agent_orchestrator")
		if err != nil {
			return domain.ExternalRunSyncResult{}, err
		}
		for _, c := range all {
			if c.Enabled {
				conns = append(conns, c)
			}
		}
	}

	res := domain.ExternalRunSyncResult{
		ConnectionID: strings.TrimSpace(connectionID),
		Connections:  len(conns),
		SyncedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	if len(conns) == 0 {
		return res, nil
	}

	activeTasks, _ := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	now := time.Now().UTC()

	for _, conn := range conns {
		orch, berr := s.buildOrchestrator(conn)
		if berr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", conn.Name, berr))
			continue
		}
		opts := parseExternalRunSyncOptions(conn)
		records, serr := orch.SyncRuns(ctx, opts)
		conn.LastCheckedAt = now.Format(time.RFC3339)
		conn.UpdatedAt = now
		if serr != nil {
			conn.LastError = serr.Error()
			_, _ = store.UpdateConnection(ctx, conn)
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", conn.Name, serr))
			continue
		}
		conn.LastError = ""
		_, _ = store.UpdateConnection(ctx, conn)

		res.Fetched += len(records)
		dirtyTaskIDs := map[string]bool{}
		for _, rec := range records {
			taskID, linkSource := resolveAutoLinkedTask(ctx, store, activeTasks, rec)
			saved, changed, uerr := store.UpsertExternalRun(ctx, domain.ExternalRun{
				ConnectionID:    conn.ID,
				Provider:        rec.Provider,
				WorkspaceName:   rec.WorkspaceName,
				ExternalIssueID: rec.ExternalIssueID,
				ExternalKey:     rec.ExternalKey,
				ExternalRunID:   rec.ExternalRunID,
				ParentKey:       rec.ParentKey,
				ProjectName:     rec.ProjectName,
				AgentName:       rec.AgentName,
				Title:           rec.Title,
				IssueStatus:     rec.IssueStatus,
				RunStatus:       rec.RunStatus,
				StartedAt:       rec.StartedAt,
				CompletedAt:     rec.CompletedAt,
				DurationSec:     rec.DurationSec,
				ResultSummary:   rec.ResultSummary,
				ErrorMessage:    rec.ErrorMessage,
				WebURL:          rec.WebURL,
				TaskID:          taskID,
				LinkSource:      linkSource,
				SyncedAt:        now,
			})
			if uerr != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("upsert %s: %v", rec.ExternalRunID, uerr))
				continue
			}
			if changed {
				res.Upserted++
				if saved.TaskID != "" {
					if saved.LinkSource == "auto" {
						res.AutoLinked++
					}
					dirtyTaskIDs[saved.TaskID] = true
				}
			}
		}
		for tid := range dirtyTaskIDs {
			_, _ = s.SyncTaskDeterministicSubtasks(ctx, tid)
		}
	}

	reconciled := s.reconcileCrossScopeExternalRuns(ctx, store, activeTasks)
	if res.Upserted > 0 || len(res.Errors) > 0 || reconciled > 0 {
		log.Printf("[external_runs] conns=%d fetched=%d changed=%d unchanged=%d auto_linked=%d reconciled=%d errors=%d",
			res.Connections, res.Fetched, res.Upserted, res.Fetched-res.Upserted, res.AutoLinked, reconciled, len(res.Errors))
	}
	return res, nil
}

// reconcileCrossScopeExternalRuns repairs historical auto-linked external runs
// whose currently bound task has a hard product/version scope conflict (never
// overriding manual links).
func (s *Service) reconcileCrossScopeExternalRuns(ctx context.Context, store *storage.Store, tasks []domain.Task) int {
	if len(tasks) == 0 {
		return 0
	}
	knownScopes := map[string]bool{}
	taskScopeByID := map[string][2]string{}
	for _, t := range tasks {
		sc, ver := extractScopePrefixAndVersion(t.Title, t.ProductLine)
		taskScopeByID[t.ID] = [2]string{sc, ver}
		if sc != "" {
			knownScopes[sc] = true
		}
	}
	if len(knownScopes) == 0 {
		return 0
	}
	runs, err := store.ListExternalRuns(ctx, storage.ExternalRunFilter{Limit: 300})
	if err != nil {
		return 0
	}
	fixed := 0
	affectedTasks := map[string]bool{}
	for _, er := range runs {
		if strings.TrimSpace(er.TaskID) == "" || er.LinkSource == "manual" {
			continue
		}
		tv, exists := taskScopeByID[er.TaskID]
		if !exists {
			continue
		}
		recScopes, recVersions := detectRecordScopes(er.Title+" "+er.ProjectName, knownScopes)
		if !externalRecordConflictsWithTask(recScopes, recVersions, tv[0], tv[1]) {
			continue
		}
		oldTaskID := er.TaskID
		newTaskID, newSource := resolveAutoLinkedTask(ctx, store, tasks, components.ExternalRunRecord{
			ExternalKey:   er.ExternalKey,
			ParentKey:     er.ParentKey,
			ProjectName:   er.ProjectName,
			Title:         er.Title,
			ResultSummary: er.ResultSummary,
		})
		if newTaskID == oldTaskID {
			newTaskID = ""
			newSource = ""
		}
		if _, lerr := store.LinkExternalRunTask(ctx, er.ID, newTaskID, newSource); lerr == nil {
			fixed++
			affectedTasks[oldTaskID] = true
			if newTaskID != "" {
				affectedTasks[newTaskID] = true
			}
		}
	}
	for tid := range affectedTasks {
		_, _ = s.SyncTaskDeterministicSubtasks(ctx, tid)
	}
	return fixed
}

func externalRecordConflictsWithTask(recScopes map[string]bool, recScopeVersions map[string]string, taskScope, taskVer string) bool {
	if taskScope == "" || len(recScopes) == 0 {
		return false
	}
	if !recScopes[taskScope] {
		return true
	}
	if taskVer != "" {
		if rv := recScopeVersions[taskScope]; rv != "" && rv != taskVer {
			return true
		}
	}
	return false
}

// resolveAutoLinkedTask performs conservative 2-tier task matching:
//  1. Inherit existing task link by external key or parent issue key.
//  2. Score active tasks by shared issue keys or specific title/project tokens.
//
// Returns ("", "") when no high-confidence match exists so unrelated runs stay
// cleanly unlinked until the user optionally binds them.
func resolveAutoLinkedTask(ctx context.Context, store *storage.Store, tasks []domain.Task, rec components.ExternalRunRecord) (string, string) {
	// Build generic scope prefixes from active tasks (product_line or leading ASCII identifier)
	// so runs explicitly tagged with one product/version never cross-link into another
	// (including rejecting previously mis-linked Tier-1 inherited keys).
	knownScopes := map[string]bool{}
	taskScopes := make([]string, len(tasks))
	taskVersions := make([]string, len(tasks))
	taskScopeByID := make(map[string][2]string, len(tasks))
	for i, t := range tasks {
		sc, ver := extractScopePrefixAndVersion(t.Title, t.ProductLine)
		taskScopes[i] = sc
		taskVersions[i] = ver
		taskScopeByID[t.ID] = [2]string{sc, ver}
		if sc != "" {
			knownScopes[sc] = true
		}
	}
	recScopes, recScopeVersions := detectRecordScopes(rec.Title+" "+rec.ProjectName, knownScopes)

	isCompatibleTask := func(tid string) bool {
		if tid == "" {
			return false
		}
		tv, ok := taskScopeByID[tid]
		if !ok {
			return true
		}
		return !externalRecordConflictsWithTask(recScopes, recScopeVersions, tv[0], tv[1])
	}

	if tid := store.FindLinkedTaskByExternalKey(ctx, rec.ExternalKey); isCompatibleTask(tid) {
		return tid, "auto"
	}
	if rec.ParentKey != "" {
		if tid := store.FindLinkedTaskByExternalKey(ctx, rec.ParentKey); isCompatibleTask(tid) {
			return tid, "auto"
		}
	}

	corpus := strings.ToLower(strings.Join([]string{rec.Title, rec.ProjectName, rec.ResultSummary}, " "))
	recTokens := extractMatchTokens(rec.Title + " " + rec.ProjectName)
	if len(recTokens) == 0 && len(corpus) == 0 {
		return "", ""
	}

	bestTaskID := ""
	bestScore := 0
	secondScore := 0

	for i, t := range tasks {
		taskScope := taskScopes[i]
		taskVer := taskVersions[i]
		if externalRecordConflictsWithTask(recScopes, recScopeVersions, taskScope, taskVer) {
			continue
		}

		score := 0
		if taskScope != "" && recScopes[taskScope] {
			score += 3
		}
		titleLower := strings.ToLower(strings.TrimSpace(t.Title))
		if titleLower != "" && len([]rune(titleLower)) >= 4 && strings.Contains(corpus, titleLower) {
			score += 6
		}
		if t.AutoScope != nil {
			for _, kw := range t.AutoScope.TitleKeywords {
				kwLower := strings.ToLower(strings.TrimSpace(kw))
				if len([]rune(kwLower)) >= 3 && strings.Contains(corpus, kwLower) {
					score += 4
				}
			}
		}
		taskTokens := extractMatchTokens(t.Title)
		overlap := 0
		for tok := range taskTokens {
			if recTokens[tok] {
				overlap++
			}
		}
		if overlap >= 2 {
			score += overlap * 2
		}

		if score > bestScore {
			secondScore = bestScore
			bestScore = score
			bestTaskID = t.ID
		} else if score > secondScore {
			secondScore = score
		}
	}

	// Require strong, unambiguous match (score >= 4 and strictly ahead of runner-up).
	if bestScore >= 4 && bestScore > secondScore {
		return bestTaskID, "auto"
	}
	return "", ""
}

var (
	leadingScopeRe = regexp.MustCompile(`(?i)^\s*([a-z][a-z0-9_-]{1,15}?)(?:[\s_-]*v?(\d+\.\d+(?:\.\d+)?))?(?:\b|[^a-z0-9])`)
	inlineScopeRe  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])([a-z][a-z]{1,11})(?:[\s_-]*v?(\d+\.\d+(?:\.\d+)?))?(?:$|[^a-z])`)
)

// extractScopePrefixAndVersion derives a neutral scope prefix (e.g. product code)
// and optional semantic version from a task's explicit product_line or leading title token.
func extractScopePrefixAndVersion(title, productLine string) (string, string) {
	pl := strings.ToLower(strings.TrimSpace(productLine))
	if pl != "" {
		if m := leadingScopeRe.FindStringSubmatch(pl); len(m) >= 2 {
			cand := normalizeScopePrefix(m[1])
			if cand != "" {
				ver := ""
				if len(m) >= 3 {
					ver = strings.TrimSpace(m[2])
				}
				return cand, ver
			}
		}
	}
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return "", ""
	}
	if m := leadingScopeRe.FindStringSubmatch(trimmed); len(m) >= 2 {
		cand := normalizeScopePrefix(m[1])
		ver := ""
		if len(m) >= 3 {
			ver = strings.TrimSpace(m[2])
		}
		return cand, ver
	}
	return "", ""
}

func normalizeScopePrefix(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	// Strip trailing digits if any leaked into prefix
	end := len(s)
	for end > 0 && s[end-1] >= '0' && s[end-1] <= '9' {
		end--
	}
	s = strings.TrimRight(s[:end], "-_")
	if len(s) < 2 || isStopMatchToken(s) {
		return ""
	}
	return s
}

func detectRecordScopes(text string, knownScopes map[string]bool) (map[string]bool, map[string]string) {
	scopes := map[string]bool{}
	versions := map[string]string{}
	if len(knownScopes) == 0 || strings.TrimSpace(text) == "" {
		return scopes, versions
	}
	for _, m := range inlineScopeRe.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		sc := strings.ToLower(strings.TrimSpace(m[1]))
		if !knownScopes[sc] {
			continue
		}
		scopes[sc] = true
		if len(m) >= 3 && strings.TrimSpace(m[2]) != "" && versions[sc] == "" {
			versions[sc] = strings.TrimSpace(m[2])
		}
	}
	return scopes, versions
}

func extractMatchTokens(s string) map[string]bool {
	out := map[string]bool{}
	var cur []rune
	flush := func() {
		if len(cur) == 0 {
			return
		}
		tok := strings.ToLower(string(cur))
		if len([]rune(tok)) >= 2 && !isStopMatchToken(tok) {
			out[tok] = true
		}
		// Split leading ASCII letter prefix from version digits (e.g. "App4.4.0" -> "app").
		prefixEnd := 0
		for prefixEnd < len(cur) && cur[prefixEnd] < 128 && unicode.IsLetter(cur[prefixEnd]) {
			prefixEnd++
		}
		if prefixEnd >= 2 && prefixEnd < len(cur) && unicode.IsDigit(cur[prefixEnd]) {
			prefix := strings.ToLower(string(cur[:prefixEnd]))
			if !isStopMatchToken(prefix) {
				out[prefix] = true
			}
		}
		cur = cur[:0]
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '.' || r == '_' {
			if unicode.Is(unicode.Han, r) {
				flush()
				// Group contiguous CJK characters separately below
			}
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()

	// Also add contiguous 2-char CJK bigrams from significant words so Chinese task titles match reliably.
	var hanBuf []rune
	flushHan := func() {
		if len(hanBuf) >= 2 {
			full := string(hanBuf)
			if len(hanBuf) <= 6 && !isStopMatchToken(full) {
				out[full] = true
			}
			for i := 0; i+2 <= len(hanBuf); i++ {
				bg := string(hanBuf[i : i+2])
				if !isStopMatchToken(bg) {
					out[bg] = true
				}
			}
		}
		hanBuf = hanBuf[:0]
	}
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			hanBuf = append(hanBuf, r)
		} else {
			flushHan()
		}
	}
	flushHan()
	return out
}

func isStopMatchToken(tok string) bool {
	switch tok {
	case "修复", "优化", "测试", "回归", "补测", "任务", "问题", "功能", "适配", "自动", "执行", "批量", "全量", "阶段",
		"fix", "test", "bug", "run", "task", "auto", "batch", "ci", "cd":
		return true
	}
	return false
}

func formatExternalRunDuration(sec int) string {
	if sec <= 0 {
		return ""
	}
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	m := sec / 60
	s := sec % 60
	if m < 60 {
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm%ds", m, s)
	}
	h := m / 60
	rm := m % 60
	return fmt.Sprintf("%dh%dm", h, rm)
}

func externalRunStatusLabel(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "succeeded":
		return "成功"
	case "failed":
		return "失败"
	case "running":
		return "执行中"
	case "canceled":
		return "已取消"
	default:
		return "排队中"
	}
}
