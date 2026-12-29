// Package multica 实现面向 Multica 自主 Agent 编排平台的 L2 components.AgentOrchestrator、
// components.OrchestratorDispatcher 与 components.OrchestratorReplier 适配器。
//
// 认证与上游协议兼容策略：
//   - 认证使用 Bearer Token（PAT），工作区上下文通过 X-Workspace-ID 请求头透传，
//     NormalizeBaseURL 会自动剥离末尾 /api 防止重复拼接；
//   - 上游不同版本接口可能返回裸 JSON 数组或 {"issues"/"runs"/"comments": [...]} 包装对象，
//     统一通过泛型辅助函数 unmarshalListOrWrapped / unmarshalObjectOrWrapped 兼容；
//   - 同步时间窗内对活跃状态（in_progress / in_review / running / queued）始终放行，避免长耗时任务被截断；
//   - ReplyIssue 在 Resume=true 时自动注入 Multica 原生 Agent @mention 语法唤醒执行，并严格遵守
//     “先提交评论、再执行 blocked -> todo 解阻”的顺序，消除 Agent 被提前唤醒却读不到最新人工反馈的竞态。
package multica

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/platform/textutil"
)

type Config struct {
	ID      string
	Name    string
	BaseURL string
	Secret  string
	Options map[string]string
}

type Client struct {
	cfg  Config
	http *http.Client
}

var _ components.AgentOrchestrator = (*Client)(nil)
var _ components.OrchestratorDispatcher = (*Client)(nil)
var _ components.OrchestratorReplier = (*Client)(nil)

func init() {
	components.RegisterOrchestratorDriver(components.OrchestratorDriverSpec{
		Driver:             "multica",
		SupportedAuthTypes: []string{"pat"},
		DefaultAuthType:    "pat",
		NormalizeBaseURL: func(raw string) string {
			u := strings.TrimRight(strings.TrimSpace(raw), "/")
			u = strings.TrimSuffix(u, "/api")
			return u
		},
		NewClient: func(cfg components.DriverConfig) components.AgentOrchestrator {
			return New(Config{
				ID:      cfg.ID,
				Name:    cfg.Name,
				BaseURL: cfg.BaseURL,
				Secret:  cfg.Secret,
				Options: cfg.Options,
			})
		},
	})
}

func New(cfg Config) *Client {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.BaseURL = strings.TrimSuffix(cfg.BaseURL, "/api")
	return &Client{
		cfg:  cfg,
		http: &http.Client{Timeout: 25 * time.Second},
	}
}

func (c *Client) ID() string            { return c.cfg.ID }
func (c *Client) Kind() components.Kind { return components.KindAgentOrchestrator }
func (c *Client) Driver() string        { return "multica" }
func (c *Client) Name() string          { return c.cfg.Name }

func (c *Client) Health(ctx context.Context) components.Status {
	who, err := c.TestConnection(ctx)
	now := time.Now().UTC()
	if err != nil {
		return components.Status{
			ID:        c.cfg.ID,
			Kind:      components.KindAgentOrchestrator,
			Driver:    "multica",
			Name:      c.cfg.Name,
			Enabled:   true,
			State:     components.HealthDegraded,
			Detail:    err.Error(),
			CheckedAt: now,
		}
	}
	return components.Status{
		ID:        c.cfg.ID,
		Kind:      components.KindAgentOrchestrator,
		Driver:    "multica",
		Name:      c.cfg.Name,
		Enabled:   true,
		State:     components.HealthReady,
		Detail:    fmt.Sprintf("已连接 Multica (%s)", who),
		CheckedAt: now,
	}
}

type apiUser struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

type apiWorkspace struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	IssuePrefix string `json:"issue_prefix"`
}

type apiAgent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type apiProject struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type apiIssue struct {
	ID             string `json:"id"`
	WorkspaceID    string `json:"workspace_id"`
	Identifier     string `json:"identifier"`
	Title          string `json:"title"`
	Status         string `json:"status"`
	StatusName     string `json:"status_name"`
	ParentIssueID  string `json:"parent_issue_id"`
	ProjectID      string `json:"project_id"`
	CreatorID      string `json:"creator_id"`
	AssigneeType   string `json:"assignee_type"`
	AssigneeID     string `json:"assignee_id"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
	LastActivityAt string `json:"last_activity_at"`
}

type apiTaskRun struct {
	ID             string          `json:"id"`
	IssueID        string          `json:"issue_id"`
	AgentID        string          `json:"agent_id"`
	Status         string          `json:"status"`
	StartedAt      string          `json:"started_at"`
	CompletedAt    string          `json:"completed_at"`
	CreatedAt      string          `json:"created_at"`
	Error          string          `json:"error"`
	TriggerSummary string          `json:"trigger_summary"`
	Result         json.RawMessage `json:"result"`
}

type apiComment struct {
	ID         string `json:"id"`
	AuthorType string `json:"author_type"`
	AuthorID   string `json:"author_id"`
	Content    string `json:"content"`
	CreatedAt  string `json:"created_at"`
}

type apiAutopilot struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type apiAutopilotRun struct {
	ID          string `json:"id"`
	AutopilotID string `json:"autopilot_id"`
	IssueID     string `json:"issue_id"`
	Status      string `json:"status"`
	TriggeredAt string `json:"triggered_at"`
	CreatedAt   string `json:"created_at"`
}

// TestConnection 依次调用 GET /api/me 与 GET /api/workspaces 验证 Bearer Token 有效性并返回可见工作区摘要。
func (c *Client) TestConnection(ctx context.Context) (string, error) {
	var me apiUser
	if err := c.getJSON(ctx, "/api/me", "", nil, &me); err != nil {
		return "", err
	}
	var wss []apiWorkspace
	if err := c.getJSON(ctx, "/api/workspaces", "", nil, &wss); err != nil {
		return "", err
	}
	label := strings.TrimSpace(me.Name)
	if label == "" {
		label = strings.TrimSpace(me.Email)
	}
	if label == "" {
		label = "authenticated"
	}
	if len(wss) > 0 {
		names := make([]string, 0, len(wss))
		for _, ws := range wss {
			n := strings.TrimSpace(ws.Name)
			if n == "" {
				n = strings.TrimSpace(ws.Slug)
			}
			if n != "" {
				names = append(names, n)
			}
		}
		if len(names) > 0 {
			return fmt.Sprintf("%s · 工作区: %s", label, strings.Join(names, ", ")), nil
		}
	}
	return label, nil
}

// SyncRuns 按配置的归属范围（我创建的 / 指派给我的 / Autopilot 过滤）与时间窗口拉取目标工作区内的运行记录。
// 当调用方未设置任何筛选开关时，默认仅同步当前认证用户创建的工单，避免拉取全工作区无关噪声。
func (c *Client) SyncRuns(ctx context.Context, opts components.ExternalRunSyncOptions) ([]components.ExternalRunRecord, error) {
	var me apiUser
	if err := c.getJSON(ctx, "/api/me", "", nil, &me); err != nil {
		return nil, fmt.Errorf("multica /api/me: %w", err)
	}
	var allWorkspaces []apiWorkspace
	if err := c.getJSON(ctx, "/api/workspaces", "", nil, &allWorkspaces); err != nil {
		return nil, fmt.Errorf("multica /api/workspaces: %w", err)
	}

	workspaces := filterWorkspaces(allWorkspaces, opts.Workspaces)
	if len(workspaces) == 0 {
		return nil, nil
	}

	windowDays := opts.WindowDays
	if windowDays <= 0 {
		windowDays = 14
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -windowDays)

	maxIssues := opts.MaxIssuesPerWS
	if maxIssues <= 0 {
		maxIssues = 100
	}

	// Default to creator-owned issues if caller left all ownership/autopilot filters empty.
	syncCreated := opts.SyncCreatedByMe
	syncAssigned := opts.SyncAssignedToMe
	if !syncCreated && !syncAssigned && len(opts.AutopilotFilter) == 0 {
		syncCreated = true
	}

	appURL := strings.TrimRight(strings.TrimSpace(opts.AppURL), "/")
	if appURL == "" && c.cfg.Options != nil {
		appURL = strings.TrimRight(strings.TrimSpace(c.cfg.Options["app_url"]), "/")
	}

	var records []components.ExternalRunRecord
	for _, ws := range workspaces {
		wsRecords, err := c.syncWorkspace(ctx, ws, me.ID, appURL, syncCreated, syncAssigned, opts, cutoff, maxIssues)
		if err != nil {
			return nil, fmt.Errorf("multica workspace %s: %w", ws.Name, err)
		}
		records = append(records, wsRecords...)
	}
	return records, nil
}

func (c *Client) syncWorkspace(
	ctx context.Context,
	ws apiWorkspace,
	userID, appURL string,
	syncCreated, syncAssigned bool,
	opts components.ExternalRunSyncOptions,
	cutoff time.Time,
	maxIssues int,
) ([]components.ExternalRunRecord, error) {
	agentNames := c.fetchAgentMap(ctx, ws.ID)
	projectNames := c.fetchProjectMap(ctx, ws.ID)

	issueMap := map[string]apiIssue{}
	var issueOrder []string
	addIssue := func(iss apiIssue) {
		if iss.ID == "" {
			return
		}
		if _, exists := issueMap[iss.ID]; !exists {
			issueOrder = append(issueOrder, iss.ID)
		}
		issueMap[iss.ID] = iss
	}

	if syncCreated && userID != "" {
		list, err := c.listIssues(ctx, ws.ID, url.Values{
			"creator_id":     {userID},
			"include_closed": {"true"},
			"limit":          {strconv.Itoa(maxIssues)},
		})
		if err != nil {
			return nil, err
		}
		for _, iss := range list {
			addIssue(iss)
		}
	}

	if syncAssigned && userID != "" {
		list, err := c.listIssues(ctx, ws.ID, url.Values{
			"assignee_id":    {userID},
			"include_closed": {"true"},
			"limit":          {strconv.Itoa(maxIssues)},
		})
		if err != nil {
			return nil, err
		}
		for _, iss := range list {
			addIssue(iss)
		}
	}

	if len(opts.AutopilotFilter) > 0 {
		if apIssues, err := c.fetchAutopilotIssues(ctx, ws.ID, opts.AutopilotFilter, cutoff); err == nil {
			for _, iss := range apIssues {
				addIssue(iss)
			}
		}
	}

	parentKeyCache := map[string]string{}
	for _, iss := range issueMap {
		if iss.ID != "" && iss.Identifier != "" {
			parentKeyCache[iss.ID] = iss.Identifier
		}
	}

	wsName := strings.TrimSpace(ws.Name)
	if wsName == "" {
		wsName = strings.TrimSpace(ws.Slug)
	}
	wsSlug := strings.TrimSpace(ws.Slug)
	if wsSlug == "" {
		wsSlug = ws.ID
	}

	var out []components.ExternalRunRecord
	for _, issueID := range issueOrder {
		iss := issueMap[issueID]
		if !issueWithinWindow(iss, cutoff) {
			continue
		}
		projectName := projectNames[iss.ProjectID]
		if len(opts.ProjectFilter) > 0 && !matchesAnyToken(opts.ProjectFilter, projectName, iss.ProjectID) {
			continue
		}

		runs, err := c.listIssueTaskRuns(ctx, ws.ID, iss.ID)
		if err != nil || len(runs) == 0 {
			continue
		}

		parentKey := ""
		if strings.TrimSpace(iss.ParentIssueID) != "" {
			if cached, ok := parentKeyCache[iss.ParentIssueID]; ok {
				parentKey = cached
			} else if parent, perr := c.getIssue(ctx, ws.ID, iss.ParentIssueID); perr == nil && parent.Identifier != "" {
				parentKey = parent.Identifier
				parentKeyCache[iss.ParentIssueID] = parentKey
			}
		}

		var cachedAgentComment string
		fetchedComments := false

		for _, run := range runs {
			if run.ID == "" {
				continue
			}
			runTime := textutil.FirstValidTime(run.CompletedAt, run.StartedAt, run.CreatedAt)
			if !runTime.IsZero() && runTime.Before(cutoff) && !isActiveRunStatus(normalizeRunStatus(run.Status)) {
				continue
			}

			agentName := strings.TrimSpace(agentNames[run.AgentID])
			if agentName == "" {
				agentName = strings.TrimSpace(run.AgentID)
			}
			if len(opts.AgentFilter) > 0 && !matchesAnyToken(opts.AgentFilter, agentName, run.AgentID) {
				continue
			}

			summary, fromRawOutput := extractRunResultSummary(run.Result)
			if summary == "" || (fromRawOutput && (looksLikeProgressStream(summary) || len([]rune(summary)) > 1500)) {
				if !fetchedComments {
					cachedAgentComment = c.fetchLatestAgentComment(ctx, ws.ID, iss.ID)
					fetchedComments = true
				}
				if strings.TrimSpace(cachedAgentComment) != "" {
					summary = cachedAgentComment
					fromRawOutput = false
				}
			}
			if fromRawOutput {
				summary = truncateTailRunes(strings.TrimSpace(summary), 2000)
			} else {
				summary = textutil.TruncateRunes(strings.TrimSpace(summary), 2000)
			}

			startedAt := strings.TrimSpace(run.StartedAt)
			if startedAt == "" {
				startedAt = strings.TrimSpace(run.CreatedAt)
			}
			completedAt := strings.TrimSpace(run.CompletedAt)
			durationSec := computeDurationSec(startedAt, completedAt)

			webURL := ""
			if appURL != "" && iss.ID != "" {
				webURL = fmt.Sprintf("%s/%s/issues/%s", appURL, url.PathEscape(wsSlug), url.PathEscape(iss.ID))
			}

			issueStatus := strings.TrimSpace(iss.StatusName)
			if issueStatus == "" {
				issueStatus = strings.TrimSpace(iss.Status)
			}

			out = append(out, components.ExternalRunRecord{
				Provider:        "multica",
				WorkspaceName:   wsName,
				ExternalIssueID: iss.ID,
				ExternalKey:     strings.TrimSpace(iss.Identifier),
				ExternalRunID:   run.ID,
				ParentKey:       parentKey,
				ProjectName:     projectName,
				AgentName:       agentName,
				Title:           strings.TrimSpace(iss.Title),
				IssueStatus:     issueStatus,
				RunStatus:       normalizeRunStatus(run.Status),
				StartedAt:       startedAt,
				CompletedAt:     completedAt,
				DurationSec:     durationSec,
				ResultSummary:   summary,
				ErrorMessage:    textutil.TruncateRunes(strings.TrimSpace(run.Error), 1000),
				WebURL:          webURL,
			})
		}
	}
	return out, nil
}

// unmarshalListOrWrapped 兼容 Multica 接口两种列表响应形态：顶层 JSON 数组或按候选键包装的对象字段。
func unmarshalListOrWrapped[T any](raw []byte, keys ...string) ([]T, error) {
	var list []T
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	for _, k := range keys {
		if part, ok := obj[k]; ok && len(bytes.TrimSpace(part)) > 0 {
			var sub []T
			if err := json.Unmarshal(part, &sub); err == nil {
				return sub, nil
			}
		}
	}
	return nil, nil
}

// unmarshalObjectOrWrapped 兼容单对象接口返回直接对象或嵌套在指定键下的对象（如 {"issue":{...}}）。
func unmarshalObjectOrWrapped[T any](raw []byte, key string, isEmpty func(T) bool) T {
	var direct T
	if err := json.Unmarshal(raw, &direct); err == nil && !isEmpty(direct) {
		return direct
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil {
		if part, ok := obj[key]; ok {
			var nested T
			if json.Unmarshal(part, &nested) == nil && !isEmpty(nested) {
				return nested
			}
		}
	}
	return direct
}

func (c *Client) fetchAgentMap(ctx context.Context, workspaceID string) map[string]string {
	out := map[string]string{}
	raw, err := c.getRaw(ctx, "/api/agents", workspaceID, nil)
	if err != nil {
		return out
	}
	list, _ := unmarshalListOrWrapped[apiAgent](raw, "agents")
	for _, a := range list {
		if a.ID != "" && a.Name != "" {
			out[a.ID] = a.Name
		}
	}
	return out
}

func (c *Client) fetchProjectMap(ctx context.Context, workspaceID string) map[string]string {
	out := map[string]string{}
	raw, err := c.getRaw(ctx, "/api/projects", workspaceID, nil)
	if err != nil {
		return out
	}
	list, _ := unmarshalListOrWrapped[apiProject](raw, "projects")
	for _, p := range list {
		if p.ID != "" && p.Name != "" {
			out[p.ID] = p.Name
		}
	}
	return out
}

func (c *Client) listIssues(ctx context.Context, workspaceID string, query url.Values) ([]apiIssue, error) {
	raw, err := c.getRaw(ctx, "/api/issues", workspaceID, query)
	if err != nil {
		return nil, err
	}
	return unmarshalListOrWrapped[apiIssue](raw, "issues")
}

func (c *Client) getIssue(ctx context.Context, workspaceID, issueID string) (apiIssue, error) {
	var iss apiIssue
	err := c.getJSON(ctx, "/api/issues/"+url.PathEscape(issueID), workspaceID, nil, &iss)
	return iss, err
}

func (c *Client) listIssueTaskRuns(ctx context.Context, workspaceID, issueID string) ([]apiTaskRun, error) {
	raw, err := c.getRaw(ctx, "/api/issues/"+url.PathEscape(issueID)+"/task-runs", workspaceID, nil)
	if err != nil {
		return nil, err
	}
	return unmarshalListOrWrapped[apiTaskRun](raw, "runs", "tasks")
}

func (c *Client) fetchLatestAgentComment(ctx context.Context, workspaceID, issueID string) string {
	raw, err := c.getRaw(ctx, "/api/issues/"+url.PathEscape(issueID)+"/comments", workspaceID, nil)
	if err != nil {
		return ""
	}
	comments, _ := unmarshalListOrWrapped[apiComment](raw, "comments")
	latest := ""
	var latestTime time.Time
	for _, cm := range comments {
		if !strings.EqualFold(strings.TrimSpace(cm.AuthorType), "agent") {
			continue
		}
		content := strings.TrimSpace(cm.Content)
		if content == "" {
			continue
		}
		t := textutil.FirstValidTime(cm.CreatedAt)
		if latest == "" || (!t.IsZero() && (latestTime.IsZero() || t.After(latestTime))) {
			latest = content
			latestTime = t
		}
	}
	return latest
}

func (c *Client) fetchAutopilotIssues(ctx context.Context, workspaceID string, filter []string, cutoff time.Time) ([]apiIssue, error) {
	raw, err := c.getRaw(ctx, "/api/autopilots", workspaceID, nil)
	if err != nil {
		return nil, err
	}
	list, _ := unmarshalListOrWrapped[apiAutopilot](raw, "autopilots")

	var out []apiIssue
	seenIssue := map[string]bool{}
	for _, ap := range list {
		if !matchesAnyToken(filter, ap.Title, ap.ID) {
			continue
		}
		rRaw, err := c.getRaw(ctx, "/api/autopilots/"+url.PathEscape(ap.ID)+"/runs", workspaceID, nil)
		if err != nil {
			continue
		}
		runs, _ := unmarshalListOrWrapped[apiAutopilotRun](rRaw, "runs")
		for _, r := range runs {
			if r.IssueID == "" || seenIssue[r.IssueID] {
				continue
			}
			rt := textutil.FirstValidTime(r.TriggeredAt, r.CreatedAt)
			if !rt.IsZero() && rt.Before(cutoff) {
				continue
			}
			seenIssue[r.IssueID] = true
			if iss, err := c.getIssue(ctx, workspaceID, r.IssueID); err == nil && iss.ID != "" {
				out = append(out, iss)
			}
		}
	}
	return out, nil
}

func (c *Client) getJSON(ctx context.Context, path, workspaceID string, query url.Values, dst any) error {
	raw, err := c.getRaw(ctx, path, workspaceID, query)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("解析 Multica 响应失败 (%s): %w", path, err)
	}
	return nil
}

func (c *Client) getRaw(ctx context.Context, path, workspaceID string, query url.Values) ([]byte, error) {
	if c.cfg.BaseURL == "" {
		return nil, fmt.Errorf("Multica 服务地址不能为空")
	}
	fullURL := c.cfg.BaseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if tok := strings.TrimSpace(c.cfg.Secret); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if ws := strings.TrimSpace(workspaceID); ws != "" {
		req.Header.Set("X-Workspace-ID", ws)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 Multica 失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 240 {
			snippet = snippet[:240]
		}
		return nil, fmt.Errorf("Multica API %s 返回 HTTP %d: %s", path, resp.StatusCode, snippet)
	}
	return body, nil
}

func (c *Client) postJSON(ctx context.Context, path, workspaceID string, payload any, dst any) error {
	return c.doJSON(ctx, http.MethodPost, path, workspaceID, payload, dst)
}

func (c *Client) putJSON(ctx context.Context, path, workspaceID string, payload any, dst any) error {
	return c.doJSON(ctx, http.MethodPut, path, workspaceID, payload, dst)
}

func (c *Client) doJSON(ctx context.Context, method, path, workspaceID string, payload any, dst any) error {
	if c.cfg.BaseURL == "" {
		return fmt.Errorf("Multica 服务地址不能为空")
	}
	rawReq, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, bytes.NewReader(rawReq))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if tok := strings.TrimSpace(c.cfg.Secret); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if ws := strings.TrimSpace(workspaceID); ws != "" {
		req.Header.Set("X-Workspace-ID", ws)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("请求 Multica 失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 320 {
			snippet = snippet[:320]
		}
		return fmt.Errorf("Multica API %s %s 返回 HTTP %d: %s", method, path, resp.StatusCode, snippet)
	}
	if dst != nil && len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, dst); err != nil {
			return fmt.Errorf("解析 Multica 响应失败 (%s): %w", path, err)
		}
	}
	return nil
}

// ListDispatchTargets 发现目标工作区及其可用 Agent / Project 清单，供任务派发选择与校验使用。
func (c *Client) ListDispatchTargets(ctx context.Context, workspaceFilter []string) ([]components.OrchestratorWorkspaceTargets, error) {
	var allWorkspaces []apiWorkspace
	if err := c.getJSON(ctx, "/api/workspaces", "", nil, &allWorkspaces); err != nil {
		return nil, fmt.Errorf("multica /api/workspaces: %w", err)
	}
	workspaces := filterWorkspaces(allWorkspaces, workspaceFilter)
	out := make([]components.OrchestratorWorkspaceTargets, 0, len(workspaces))
	for _, ws := range workspaces {
		agentMap := c.fetchAgentMap(ctx, ws.ID)
		projMap := c.fetchProjectMap(ctx, ws.ID)

		agents := make([]components.OrchestratorNamedOption, 0, len(agentMap))
		for id, name := range agentMap {
			agents = append(agents, components.OrchestratorNamedOption{ID: id, Name: name})
		}
		projects := make([]components.OrchestratorNamedOption, 0, len(projMap))
		for id, name := range projMap {
			projects = append(projects, components.OrchestratorNamedOption{ID: id, Name: name})
		}
		out = append(out, components.OrchestratorWorkspaceTargets{
			Workspace: components.OrchestratorNamedOption{ID: ws.ID, Name: ws.Name, Slug: ws.Slug},
			Agents:    agents,
			Projects:  projects,
		})
	}
	return out, nil
}

// CreateDispatchTask 根据校验并渲染后的标准工作流规格在目标 Multica 工作区创建任务，
// 支持按名称或 ID 解析 Agent、Project 与父工单，并拼装可直达前端的 WebURL。
func (c *Client) CreateDispatchTask(ctx context.Context, req components.OrchestratorDispatchRequest) (components.OrchestratorDispatchResult, error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		return components.OrchestratorDispatchResult{}, fmt.Errorf("Multica 任务标题不能为空")
	}

	var allWorkspaces []apiWorkspace
	if err := c.getJSON(ctx, "/api/workspaces", "", nil, &allWorkspaces); err != nil {
		return components.OrchestratorDispatchResult{}, fmt.Errorf("multica /api/workspaces: %w", err)
	}
	if len(allWorkspaces) == 0 {
		return components.OrchestratorDispatchResult{}, fmt.Errorf("未找到可用的 Multica 工作区")
	}

	var targetWS apiWorkspace
	wsQuery := strings.TrimSpace(req.Workspace)
	if wsQuery == "" {
		targetWS = allWorkspaces[0]
	} else {
		matched := filterWorkspaces(allWorkspaces, []string{wsQuery})
		if len(matched) == 0 {
			return components.OrchestratorDispatchResult{}, fmt.Errorf("未找到匹配的 Multica 工作区 %q", wsQuery)
		}
		targetWS = matched[0]
	}

	payload := map[string]any{
		"title":       title,
		"description": req.Description,
	}
	if st := strings.TrimSpace(req.Status); st != "" {
		payload["status"] = st
	}
	if pri := strings.TrimSpace(req.Priority); pri != "" {
		payload["priority"] = pri
	}

	var agentName string
	if ag := strings.TrimSpace(req.AssigneeAgent); ag != "" {
		agentMap := c.fetchAgentMap(ctx, targetWS.ID)
		agentID, resolvedName := resolveOptionID(agentMap, ag)
		if agentID == "" {
			return components.OrchestratorDispatchResult{}, fmt.Errorf("工作区 %s 中未找到匹配的 Agent %q", targetWS.Name, ag)
		}
		payload["assignee_type"] = "agent"
		payload["assignee_id"] = agentID
		agentName = resolvedName
	}

	var projectName string
	if proj := strings.TrimSpace(req.Project); proj != "" {
		projMap := c.fetchProjectMap(ctx, targetWS.ID)
		projID, resolvedName := resolveOptionID(projMap, proj)
		if projID == "" {
			return components.OrchestratorDispatchResult{}, fmt.Errorf("工作区 %s 中未找到匹配的项目 %q", targetWS.Name, proj)
		}
		payload["project_id"] = projID
		projectName = resolvedName
	}

	var parentKey string
	if parentRef := strings.TrimSpace(req.ParentIssue); parentRef != "" {
		parentIss, perr := c.getIssue(ctx, targetWS.ID, parentRef)
		if perr != nil || parentIss.ID == "" {
			return components.OrchestratorDispatchResult{}, fmt.Errorf("工作区 %s 中未找到父任务 %q: %v", targetWS.Name, parentRef, perr)
		}
		payload["parent_issue_id"] = parentIss.ID
		parentKey = parentIss.Identifier
		if parentKey == "" {
			parentKey = parentRef
		}
	}

	var rawResp json.RawMessage
	if err := c.postJSON(ctx, "/api/issues", targetWS.ID, payload, &rawResp); err != nil {
		return components.OrchestratorDispatchResult{}, err
	}
	created := unmarshalObjectOrWrapped(rawResp, "issue", func(v apiIssue) bool { return v.ID == "" })

	appURL := strings.TrimRight(strings.TrimSpace(req.AppURL), "/")
	if appURL == "" && c.cfg.Options != nil {
		appURL = strings.TrimRight(strings.TrimSpace(c.cfg.Options["app_url"]), "/")
	}
	if appURL == "" {
		appURL = c.cfg.BaseURL
	}
	webURL := ""
	wsSlug := strings.TrimSpace(targetWS.Slug)
	if wsSlug == "" {
		wsSlug = strings.TrimSpace(targetWS.Name)
	}
	if appURL != "" && wsSlug != "" && created.Identifier != "" {
		webURL = fmt.Sprintf("%s/%s/issues/%s", appURL, url.PathEscape(wsSlug), url.PathEscape(created.Identifier))
	}

	return components.OrchestratorDispatchResult{
		Provider:        "multica",
		WorkspaceID:     targetWS.ID,
		WorkspaceName:   targetWS.Name,
		ExternalIssueID: created.ID,
		ExternalKey:     created.Identifier,
		Title:           textutil.NonEmpty(created.Title, title),
		IssueStatus:     textutil.NonEmpty(created.Status, "todo"),
		AgentName:       agentName,
		ProjectName:     projectName,
		ParentKey:       parentKey,
		WebURL:          webURL,
	}, nil
}

func (c *Client) resolveWorkspace(ctx context.Context, wsQuery string) (apiWorkspace, error) {
	var allWorkspaces []apiWorkspace
	if err := c.getJSON(ctx, "/api/workspaces", "", nil, &allWorkspaces); err != nil {
		return apiWorkspace{}, fmt.Errorf("multica /api/workspaces: %w", err)
	}
	if len(allWorkspaces) == 0 {
		return apiWorkspace{}, fmt.Errorf("未找到可用的 Multica 工作区")
	}
	q := strings.TrimSpace(wsQuery)
	if q == "" {
		return allWorkspaces[0], nil
	}
	matched := filterWorkspaces(allWorkspaces, []string{q})
	if len(matched) == 0 {
		return apiWorkspace{}, fmt.Errorf("未找到匹配的 Multica 工作区 %q", q)
	}
	return matched[0], nil
}

// ListIssueComments returns comments on a Multica issue ordered as returned by the API.
func (c *Client) ListIssueComments(ctx context.Context, workspace, issueID string) ([]components.OrchestratorIssueComment, error) {
	issueID = strings.TrimSpace(issueID)
	if issueID == "" {
		return nil, fmt.Errorf("Multica 工单 ID 不能为空")
	}
	ws, err := c.resolveWorkspace(ctx, workspace)
	if err != nil {
		return nil, err
	}
	agentMap := c.fetchAgentMap(ctx, ws.ID)
	raw, err := c.getRaw(ctx, "/api/issues/"+url.PathEscape(issueID)+"/comments", ws.ID, nil)
	if err != nil {
		return nil, err
	}
	list, err := unmarshalListOrWrapped[apiComment](raw, "comments")
	if err != nil {
		return nil, fmt.Errorf("解析 Multica 评论列表失败: %w", err)
	}
	out := make([]components.OrchestratorIssueComment, 0, len(list))
	for _, cm := range list {
		name := ""
		if strings.EqualFold(cm.AuthorType, "agent") {
			name = agentMap[cm.AuthorID]
		}
		out = append(out, components.OrchestratorIssueComment{
			ID:         cm.ID,
			AuthorType: cm.AuthorType,
			AuthorID:   cm.AuthorID,
			AuthorName: name,
			Content:    strings.TrimSpace(cm.Content),
			CreatedAt:  cm.CreatedAt,
		})
	}
	return out, nil
}

// ReplyIssue 向 Multica 工单提交人工反馈评论；当 req.Resume 为 true 时：
//  1. 自动按受指派 Agent（或回退 AgentName）在评论前缀拼装原生唤醒语法 [@Agent](mention://agent/<id>)；
//  2. 必须先完成 POST /comments 评论落库，随后再将 blocked 状态 PUT 更新为 todo 解阻，
//     防止状态先变更触发调度器立刻重启 Agent 却尚未读取到本条人工指令（防竞态）。
// 若直接按 issueRef 查询失败（调用方传入 PROJ-123 类人类可读标识而非 UUID），自动回退在工单列表中按 Identifier 匹配。
func (c *Client) ReplyIssue(ctx context.Context, req components.OrchestratorReplyRequest) (components.OrchestratorReplyResult, error) {
	issueRef := strings.TrimSpace(req.IssueID)
	content := strings.TrimSpace(req.Content)
	if issueRef == "" {
		return components.OrchestratorReplyResult{}, fmt.Errorf("Multica 工单标识不能为空")
	}
	if content == "" {
		return components.OrchestratorReplyResult{}, fmt.Errorf("回复内容不能为空")
	}

	ws, err := c.resolveWorkspace(ctx, req.Workspace)
	if err != nil {
		return components.OrchestratorReplyResult{}, err
	}

	iss, err := c.getIssue(ctx, ws.ID, issueRef)
	if err != nil || iss.ID == "" {
		// Fallback: resolve by identifier via /api/issues list if caller passed identifier like PROJ-123
		if list, lerr := c.listIssues(ctx, ws.ID, url.Values{"include_closed": {"true"}, "limit": {"200"}}); lerr == nil {
			for _, cand := range list {
				if strings.EqualFold(strings.TrimSpace(cand.Identifier), issueRef) || cand.ID == issueRef {
					iss = cand
					err = nil
					break
				}
			}
		}
	}
	if err != nil || iss.ID == "" {
		return components.OrchestratorReplyResult{}, fmt.Errorf("未找到 Multica 工单 %q: %v", issueRef, err)
	}

	mentionedAgent := ""
	finalContent := content
	if req.Resume && !strings.Contains(finalContent, "mention://agent/") {
		agentMap := c.fetchAgentMap(ctx, ws.ID)
		var agentID, agentName string
		if iss.AssigneeID != "" {
			if nm, ok := agentMap[iss.AssigneeID]; ok {
				agentID, agentName = iss.AssigneeID, nm
			} else if strings.EqualFold(iss.AssigneeType, "agent") {
				agentID, agentName = iss.AssigneeID, textutil.NonEmpty(req.AgentName, iss.AssigneeID)
			}
		}
		if agentID == "" && strings.TrimSpace(req.AgentName) != "" {
			agentID, agentName = resolveOptionID(agentMap, req.AgentName)
		}
		if agentID != "" && agentName != "" {
			finalContent = fmt.Sprintf("[@%s](mention://agent/%s) %s", agentName, agentID, finalContent)
			mentionedAgent = agentName
		}
	}

	commentPayload := map[string]any{
		"content": finalContent,
	}
	if pid := strings.TrimSpace(req.ParentComment); pid != "" {
		commentPayload["parent_id"] = pid
	}

	var rawResp json.RawMessage
	if err := c.postJSON(ctx, "/api/issues/"+url.PathEscape(iss.ID)+"/comments", ws.ID, commentPayload, &rawResp); err != nil {
		return components.OrchestratorReplyResult{}, err
	}
	created := unmarshalObjectOrWrapped(rawResp, "comment", func(v apiComment) bool { return v.ID == "" })

	finalStatus := textutil.NonEmpty(iss.StatusName, iss.Status)
	statusChanged := false
	// 严格在评论提交成功后再解除 blocked 状态（blocked -> todo），确保被唤醒的下一轮运行必然可见新评论。
	if req.Resume && strings.EqualFold(strings.TrimSpace(iss.Status), "blocked") {
		if uerr := c.putJSON(ctx, "/api/issues/"+url.PathEscape(iss.ID), ws.ID, map[string]any{"status": "todo"}, nil); uerr == nil {
			finalStatus = "todo"
			statusChanged = true
		}
	}

	appURL := strings.TrimRight(strings.TrimSpace(req.AppURL), "/")
	if appURL == "" && c.cfg.Options != nil {
		appURL = strings.TrimRight(strings.TrimSpace(c.cfg.Options["app_url"]), "/")
	}
	if appURL == "" {
		appURL = c.cfg.BaseURL
	}
	webURL := ""
	wsSlug := textutil.NonEmpty(ws.Slug, ws.Name)
	if appURL != "" && wsSlug != "" && iss.ID != "" {
		webURL = fmt.Sprintf("%s/%s/issues/%s", appURL, url.PathEscape(wsSlug), url.PathEscape(iss.ID))
	}

	return components.OrchestratorReplyResult{
		Provider:        "multica",
		WorkspaceID:     ws.ID,
		WorkspaceName:   textutil.NonEmpty(ws.Name, ws.Slug),
		ExternalIssueID: iss.ID,
		ExternalKey:     textutil.NonEmpty(iss.Identifier, issueRef),
		CommentID:       created.ID,
		IssueStatus:     finalStatus,
		StatusChanged:   statusChanged,
		MentionedAgent:  mentionedAgent,
		WebURL:          webURL,
	}, nil
}

func resolveOptionID(m map[string]string, query string) (string, string) {
	q := strings.TrimSpace(query)
	if q == "" {
		return "", ""
	}
	if name, ok := m[q]; ok {
		return q, name
	}
	ql := strings.ToLower(q)
	for id, name := range m {
		if strings.ToLower(strings.TrimSpace(name)) == ql {
			return id, name
		}
	}
	for id, name := range m {
		if strings.Contains(strings.ToLower(name), ql) {
			return id, name
		}
	}
	return "", ""
}

func filterWorkspaces(all []apiWorkspace, allow []string) []apiWorkspace {
	if len(allow) == 0 {
		return all
	}
	var out []apiWorkspace
	for _, ws := range all {
		if matchesAnyToken(allow, ws.Name, ws.Slug, ws.ID, ws.IssuePrefix) {
			out = append(out, ws)
		}
	}
	return out
}

func matchesAnyToken(filters []string, candidates ...string) bool {
	if len(filters) == 0 {
		return true
	}
	for _, f := range filters {
		ft := strings.ToLower(strings.TrimSpace(f))
		if ft == "" {
			continue
		}
		for _, cand := range candidates {
			ct := strings.ToLower(strings.TrimSpace(cand))
			if ct == "" {
				continue
			}
			if ct == ft || strings.Contains(ct, ft) {
				return true
			}
		}
	}
	return false
}

// normalizeRunStatus 将 Multica 上游多样化的执行状态词映射为平台标准的五态枚举
// （queued / running / succeeded / failed / canceled）。
func normalizeRunStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "completed", "succeeded", "success", "done":
		return "succeeded"
	case "failed", "error", "timeout", "timed_out":
		return "failed"
	case "canceled", "cancelled", "aborted":
		return "canceled"
	case "running", "in_progress", "dispatched", "claimed", "executing":
		return "running"
	default:
		return "queued"
	}
}

func isActiveRunStatus(status string) bool {
	return status == "running" || status == "queued"
}

func extractRunResultSummary(raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", false
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return strings.TrimSpace(str), true
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil {
		for _, key := range []string{"summary", "message", "text", "output"} {
			if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v), key == "output"
			}
		}
	}
	return "", false
}

// looksLikeProgressStream 识别多轮 Agent 中间进度流水（如反复出现 "Waiting for completion"、"Probing ..."），
// 这类拼接输出开头不包含最终结论，应优先改取工单评论区最新 Agent 正式汇报或保留末尾结论。
func looksLikeProgressStream(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return false
	}
	if strings.Count(lower, "waiting for completion") >= 2 || strings.Count(lower, "waiting for ") >= 2 {
		return true
	}
	for _, prefix := range []string{
		"i have initialized",
		"wait for the ",
		"waiting for ",
		"probing ",
		"inspecting ",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// truncateTailRunes 针对多轮拼接的原始 output 保留末尾最新内容（优先对齐换行边界），避免从头部截断丢失最终结论。
func truncateTailRunes(s string, maxRunes int) string {
	runes := []rune(strings.TrimSpace(s))
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return string(runes)
	}
	tail := string(runes[len(runes)-maxRunes:])
	if nl := strings.IndexByte(tail, '\n'); nl >= 0 && nl < len(tail)/4 {
		tail = strings.TrimSpace(tail[nl+1:])
	}
	return "…\n" + tail
}

func issueWithinWindow(iss apiIssue, cutoff time.Time) bool {
	st := strings.ToLower(strings.TrimSpace(iss.Status))
	if st == "in_progress" || st == "in_review" {
		return true
	}
	t := textutil.FirstValidTime(iss.LastActivityAt, iss.UpdatedAt, iss.CreatedAt)
	if t.IsZero() {
		return true
	}
	return !t.Before(cutoff)
}

func computeDurationSec(startedAt, completedAt string) int {
	s := textutil.FirstValidTime(startedAt)
	e := textutil.FirstValidTime(completedAt)
	if s.IsZero() || e.IsZero() || e.Before(s) {
		return 0
	}
	return int(e.Sub(s).Seconds())
}
