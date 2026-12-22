// 文件职责：提供机器人 Tool Calling 通用参数解析、跨模块模糊实体消歧，以及高风险写操作的两阶段确认状态机。
// 关键不变量：所有不可逆/高风险写操作在首次调用时仅落库为带 TTL（15 分钟）和短码 C# 的 pending 预览，
// 仅在校验机器人写权限且用户显式确认且未过期后才真正分发执行，防止模型误触发破坏性变更。

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// botPendingActionTTL 为待确认高风险操作的有效期，超期后拒绝执行以防陈旧预览被误确认。
const botPendingActionTTL = 15 * time.Minute

// botToolArgs 封装 LLM Tool Calling 传入的弱类型 JSON 参数，容错处理字符串/数字/数组等常见模型序列化偏差。
type botToolArgs struct {
	raw map[string]any
}

func parseBotToolArgs(rawArgs string) botToolArgs {
	m := map[string]any{}
	if strings.TrimSpace(rawArgs) != "" {
		_ = json.Unmarshal([]byte(rawArgs), &m)
	}
	return botToolArgs{raw: m}
}

func (a botToolArgs) has(k string) bool {
	_, ok := a.raw[k]
	return ok
}

func (a botToolArgs) str(k string) string {
	v, ok := a.raw[k]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func (a botToolArgs) optStrPtr(k string) *string {
	v, ok := a.raw[k]
	if !ok || v == nil {
		return nil
	}
	s := strings.TrimSpace(fmt.Sprint(v))
	return &s
}

func (a botToolArgs) bool(k string, def bool) bool {
	v, ok := a.raw[k]
	if !ok || v == nil {
		return def
	}
	switch tv := v.(type) {
	case bool:
		return tv
	case string:
		low := strings.ToLower(strings.TrimSpace(tv))
		if low == "true" || low == "1" || low == "yes" {
			return true
		}
		if low == "false" || low == "0" || low == "no" {
			return false
		}
		return def
	case float64:
		return tv != 0
	default:
		return def
	}
}

func (a botToolArgs) optBoolPtr(k string) *bool {
	if !a.has(k) || a.raw[k] == nil {
		return nil
	}
	v := a.bool(k, false)
	return &v
}

func (a botToolArgs) int(k string, def int) int {
	v, ok := a.raw[k]
	if !ok || v == nil {
		return def
	}
	switch tv := v.(type) {
	case float64:
		return int(tv)
	case int:
		return tv
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(tv)); err == nil {
			return n
		}
		return def
	default:
		return def
	}
}

func (a botToolArgs) strSlice(k string) []string {
	v, ok := a.raw[k]
	if !ok || v == nil {
		return nil
	}
	switch tv := v.(type) {
	case []any:
		out := make([]string, 0, len(tv))
		for _, item := range tv {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return cleanStrings(tv)
	case string:
		parts := strings.FieldsFunc(tv, func(r rune) bool {
			return r == ',' || r == '，' || r == ';' || r == '；' || r == '\n'
		})
		return cleanStrings(parts)
	default:
		return nil
	}
}

func (a botToolArgs) strMap(k string) map[string]string {
	v, ok := a.raw[k]
	if !ok || v == nil {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(m))
	for mk, mv := range m {
		if mv == nil {
			continue
		}
		out[strings.TrimSpace(mk)] = strings.TrimSpace(fmt.Sprint(mv))
	}
	return out
}

func (a botToolArgs) optIntPtr(k string) *int {
	if !a.has(k) || a.raw[k] == nil {
		return nil
	}
	v := a.int(k, 0)
	return &v
}

func normalizeBotSenderKey(sender string) string {
	s := strings.TrimSpace(sender)
	if s == "" {
		return "default"
	}
	return s
}

// --- Shared Fuzzy Entity Resolvers ---

// resolveBotTask 按「精确 ID -> 关键词搜索 -> 精确标题（忽略大小写）」顺序解析任务；
// 命中多条候选时返回候选切片（最多 8 条）交由上层触发消歧提示，禁止静默猜测目标。
func (s *Service) resolveBotTask(ctx context.Context, store *storage.Store, idOrHint string, includeArchived bool) (domain.Task, []domain.Task, error) {
	needle := strings.TrimSpace(idOrHint)
	if needle == "" {
		return domain.Task{}, nil, fmt.Errorf("缺少任务 ID 或标题关键词")
	}
	if t, err := store.GetTask(ctx, needle); err == nil {
		return t, nil, nil
	}
	all, err := store.ListTasks(ctx, storage.TaskFilter{Search: needle, IncludeArchived: includeArchived})
	if err != nil {
		return domain.Task{}, nil, err
	}
	if len(all) == 0 && !includeArchived {
		all, err = store.ListTasks(ctx, storage.TaskFilter{Search: needle, IncludeArchived: true})
		if err != nil {
			return domain.Task{}, nil, err
		}
	}
	if len(all) == 0 {
		return domain.Task{}, nil, fmt.Errorf("未找到匹配「%s」的任务", needle)
	}
	if len(all) == 1 {
		return all[0], nil, nil
	}
	// Exact case-insensitive title match takes precedence.
	for _, t := range all {
		if strings.EqualFold(strings.TrimSpace(t.Title), needle) {
			return t, nil, nil
		}
	}
	if len(all) > 8 {
		all = all[:8]
	}
	return domain.Task{}, all, nil
}

// resolveBotAutoRun 优先按精确 RunID、其次按 ID 前后缀、最后按任务标题/目标关键词匹配运行记录；
// 存在多条歧义匹配时返回候选列表由用户确认。
func (s *Service) resolveBotAutoRun(ctx context.Context, store *storage.Store, idOrHint string) (domain.AutoRun, []domain.AutoRun, error) {
	needle := strings.TrimSpace(idOrHint)
	if needle == "" {
		return domain.AutoRun{}, nil, fmt.Errorf("缺少运行记录 ID（如 run-xxxxxxxx）或任务关键词")
	}
	if detail, err := store.GetAutoRunDetail(ctx, needle); err == nil {
		return detail.Run, nil, nil
	}
	runs, err := store.ListAutoRuns(ctx, "", "", 50)
	if err != nil {
		return domain.AutoRun{}, nil, err
	}
	low := strings.ToLower(needle)
	var idHits []domain.AutoRun
	var titleHits []domain.AutoRun
	for _, r := range runs {
		if strings.HasPrefix(strings.ToLower(r.ID), low) || strings.HasSuffix(strings.ToLower(r.ID), low) {
			idHits = append(idHits, r)
			continue
		}
		if strings.Contains(strings.ToLower(r.TaskTitle), low) || strings.Contains(strings.ToLower(r.Contract.Goal), low) {
			titleHits = append(titleHits, r)
		}
	}
	if len(idHits) == 1 {
		return idHits[0], nil, nil
	}
	if len(idHits) > 1 {
		if len(idHits) > 8 {
			idHits = idHits[:8]
		}
		return domain.AutoRun{}, idHits, nil
	}
	if len(titleHits) == 1 {
		return titleHits[0], nil, nil
	}
	if len(titleHits) > 1 {
		if len(titleHits) > 8 {
			titleHits = titleHits[:8]
		}
		return domain.AutoRun{}, titleHits, nil
	}
	return domain.AutoRun{}, nil, fmt.Errorf("未找到匹配「%s」的自主执行记录", needle)
}

// resolveBotWorkspaceRepo 优先匹配精确路径/名称，其次模糊匹配；多工作站存在同名仓库时返回候选供用户消歧。
func (s *Service) resolveBotWorkspaceRepo(ctx context.Context, workstationID, repoHint string) (domain.WorkspaceRepo, []domain.WorkspaceRepo, error) {
	hint := strings.TrimSpace(repoHint)
	if hint == "" {
		return domain.WorkspaceRepo{}, nil, fmt.Errorf("缺少仓库名称或本地路径")
	}
	repos, err := s.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{
		WorkstationID: strings.TrimSpace(workstationID),
	})
	if err != nil {
		return domain.WorkspaceRepo{}, nil, err
	}
	low := strings.ToLower(hint)
	var exact []domain.WorkspaceRepo
	var partial []domain.WorkspaceRepo
	for _, r := range repos {
		if strings.EqualFold(r.RepoPath, hint) ||
			strings.EqualFold(r.Name, hint) ||
			strings.EqualFold(r.RelPath, hint) {
			exact = append(exact, r)
			continue
		}
		if strings.Contains(strings.ToLower(r.Name), low) ||
			strings.Contains(strings.ToLower(r.RepoPath), low) ||
			strings.Contains(strings.ToLower(r.RelPath), low) {
			partial = append(partial, r)
		}
	}
	if len(exact) == 1 {
		return exact[0], nil, nil
	}
	if len(exact) > 1 {
		if len(exact) > 8 {
			exact = exact[:8]
		}
		return domain.WorkspaceRepo{}, exact, nil
	}
	if len(partial) == 1 {
		return partial[0], nil, nil
	}
	if len(partial) > 1 {
		if len(partial) > 8 {
			partial = partial[:8]
		}
		return domain.WorkspaceRepo{}, partial, nil
	}
	return domain.WorkspaceRepo{}, nil, fmt.Errorf("未找到匹配「%s」的仓库，可先调用 list_repos 查看可用仓库", hint)
}

func (s *Service) resolveDefaultConnectionID(ctx context.Context, store *storage.Store, kind, explicit string) (string, error) {
	if id := strings.TrimSpace(explicit); id != "" {
		return id, nil
	}
	conns, err := store.ListConnections(ctx, kind)
	if err != nil {
		return "", err
	}
	for _, c := range conns {
		if c.Enabled {
			return c.ID, nil
		}
	}
	return "", fmt.Errorf("未找到已启用的 %s 连接", kind)
}

func taskCandidatesJSON(hint string, cands []domain.Task) string {
	out := make([]map[string]any, 0, len(cands))
	for _, t := range cands {
		out = append(out, map[string]any{
			"id":     t.ID,
			"title":  t.Title,
			"status": t.Status,
		})
	}
	return mustToolJSON(map[string]any{
		"needs_disambiguation": true,
		"message":              fmt.Sprintf("匹配「%s」的任务有多条，请向用户确认具体任务并传入 task_id", hint),
		"candidates":           out,
	})
}

func runCandidatesJSON(hint string, cands []domain.AutoRun) string {
	out := make([]map[string]any, 0, len(cands))
	for _, r := range cands {
		out = append(out, map[string]any{
			"run_id":      r.ID,
			"task_title":  r.TaskTitle,
			"template_id": r.TemplateID,
			"status":      r.Status,
			"created_at":  r.CreatedAt.Format("2006-01-02 15:04"),
		})
	}
	return mustToolJSON(map[string]any{
		"needs_disambiguation": true,
		"message":              fmt.Sprintf("匹配「%s」的运行记录有多条，请向用户确认具体 run_id", hint),
		"candidates":           out,
	})
}

func repoCandidatesJSON(hint string, cands []domain.WorkspaceRepo) string {
	out := make([]map[string]any, 0, len(cands))
	for _, r := range cands {
		out = append(out, map[string]any{
			"workstation_id": r.WorkstationID,
			"name":           r.Name,
			"repo_path":      r.RepoPath,
			"rel_path":       r.RelPath,
			"branch":         r.Branch,
			"default_branch": r.DefaultBranch,
			"dirty":          r.Dirty,
		})
	}
	return mustToolJSON(map[string]any{
		"needs_disambiguation": true,
		"message":              fmt.Sprintf("匹配「%s」的仓库有多个（可能位于不同工作站或同名目录），请向用户确认具体 repo_path 或 workstation_id", hint),
		"candidates":           out,
	})
}

// --- Two-Phase Confirmation State Machine ---

type deleteTaskActionPayload struct {
	TaskID    string `json:"task_id"`
	TaskTitle string `json:"task_title"`
}

type deleteProgressActionPayload struct {
	TaskID        string `json:"task_id"`
	TaskTitle     string `json:"task_title"`
	ProgressID    string `json:"progress_id"`
	ProgressTitle string `json:"progress_title"`
}

type cancelAutoRunActionPayload struct {
	RunID     string `json:"run_id"`
	TaskTitle string `json:"task_title"`
	Status    string `json:"status"`
}

type cancelAutoRunBatchActionPayload struct {
	BatchID     string `json:"batch_id"`
	BatchTitle  string `json:"batch_title"`
	ActiveCount int    `json:"active_count"`
}

type cleanupWorktreeActionPayload struct {
	RunID        string `json:"run_id"`
	TaskTitle    string `json:"task_title"`
	WorktreePath string `json:"worktree_path"`
}

type branchActionConfirmPayload struct {
	JobID         string `json:"job_id"`
	WorkstationID string `json:"workstation_id"`
	RepoName      string `json:"repo_name"`
	RepoPath      string `json:"repo_path"`
	Operation     string `json:"operation"`
	TargetBranch  string `json:"target_branch"`
	BaseRef       string `json:"base_ref"`
}

type overwriteKnowledgeDocPayload struct {
	KBID    string `json:"kb_id"`
	KBName  string `json:"kb_name"`
	RelPath string `json:"rel_path"`
	Content string `json:"content"`
}

type deleteKnowledgeBasePayload struct {
	KBID   string `json:"kb_id"`
	KBName string `json:"kb_name"`
}

type deleteReportConfigPayload struct {
	ConfigID string `json:"config_id"`
	Name     string `json:"name"`
}

type deleteReportSnapshotPayload struct {
	SnapshotID string `json:"snapshot_id"`
	Title      string `json:"title"`
}

type disableComponentPayload struct {
	Kind string `json:"kind"` // "mcp_gateway" | "auto_runner"
}

type connectionRiskPayload struct {
	Op           string `json:"op"` // "disable" | "delete"
	ConnectionID string `json:"connection_id"`
	Name         string `json:"name"`
}

type disableLLMProfilePayload struct {
	ProfileID string `json:"profile_id"`
	Name      string `json:"name"`
}

type deleteBotRoutePayload struct {
	RouteID string `json:"route_id"`
	Name    string `json:"name"`
}

type deleteOutboxPayload struct {
	OutboxID string `json:"outbox_id"`
	Title    string `json:"title"`
}

type workflowTemplateRiskPayload struct {
	Op         string `json:"op"` // "delete" | "reset"
	TemplateID string `json:"template_id"`
	Name       string `json:"name"`
}

type deletePickupRulePayload struct {
	RuleID string `json:"rule_id"`
	Name   string `json:"name"`
}

type deleteRepoSourcePayload struct {
	SourceID string `json:"source_id"`
	Name     string `json:"name"`
}

type deleteWorkstationSourcePayload struct {
	WorkstationID string `json:"workstation_id"`
	SourceID      string `json:"source_id"`
	Name          string `json:"name"`
}

type autoTriageCreateTaskPayload struct {
	CandidateID       string                 `json:"candidate_id"`
	SourceKind        string                 `json:"source_kind"` // "thread" | "mr" | "branch"
	Title             string                 `json:"title"`
	ProductLine       string                 `json:"product_line,omitempty"`
	Reason            string                 `json:"reason,omitempty"`
	ThreadID          string                 `json:"thread_id,omitempty"`
	ThreadTitle       string                 `json:"thread_title,omitempty"`
	ThreadSource      string                 `json:"thread_source,omitempty"`
	ThreadFingerprint string                 `json:"thread_fingerprint,omitempty"`
	MR                *orphanMRCandidate     `json:"mr,omitempty"`
	Branch            *orphanBranchCandidate `json:"branch,omitempty"`
}

// stageBotPendingAction 将高风险写操作的参数载荷与 Markdown 预览持久化为待确认记录（状态 pending，分配短码 C#）。
// 调用方应将 formatPendingActionPreview 返回给模型，等待用户二次确认后再执行。
func (s *Service) stageBotPendingAction(
	ctx context.Context,
	b domain.BotInstance,
	sender string,
	actionType, targetSummary string,
	payload any,
	previewMD string,
) (domain.BotPendingAction, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BotPendingAction{}, err
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return domain.BotPendingAction{}, err
	}
	now := time.Now().UTC()
	return store.CreateBotPendingAction(ctx, domain.BotPendingAction{
		BotID:         b.ID,
		SenderID:      normalizeBotSenderKey(sender),
		ActionType:    actionType,
		TargetSummary: strings.TrimSpace(targetSummary),
		PayloadJSON:   string(rawPayload),
		PreviewMD:     strings.TrimSpace(previewMD),
		Status:        "pending",
		ExpiresAt:     now.Add(botPendingActionTTL),
		CreatedAt:     now,
	})
}

// resolveSingleOrCodedPendingAction 按发送人会话（并兼容主动推送产生的共享待确认项）查找待确认操作：
// 指定 codeOrID 时精确查找；未指定时仅在恰好存在 1 条 pending 项时自动选中，多条时返回列表要求显式编号。
func (s *Service) resolveSingleOrCodedPendingAction(ctx context.Context, store *storage.Store, botID, sender, codeOrID string) (domain.BotPendingAction, []domain.BotPendingAction, error) {
	senderKey := normalizeBotSenderKey(sender)
	code := strings.TrimSpace(codeOrID)
	if code != "" {
		act, err := store.GetBotPendingActionByCodeOrID(ctx, botID, senderKey, code)
		if err != nil && errors.Is(err, storage.ErrNotFound) && senderKey != proactiveBotSenderKey {
			act, err = store.GetBotPendingActionByCodeOrID(ctx, botID, proactiveBotSenderKey, code)
		}
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return domain.BotPendingAction{}, nil, fmt.Errorf("未找到编号为 `%s` 的待确认操作", code)
			}
			return domain.BotPendingAction{}, nil, err
		}
		return act, nil, nil
	}
	pending, err := store.ListBotPendingActions(ctx, botID, senderKey, "pending", 10)
	if err != nil {
		return domain.BotPendingAction{}, nil, err
	}
	if senderKey != proactiveBotSenderKey {
		if shared, serr := store.ListBotPendingActions(ctx, botID, proactiveBotSenderKey, "pending", 10); serr == nil && len(shared) > 0 {
			pending = append(pending, shared...)
		}
	}
	if len(pending) == 0 {
		return domain.BotPendingAction{}, nil, fmt.Errorf("当前会话没有待确认的高风险操作")
	}
	if len(pending) > 1 {
		return domain.BotPendingAction{}, pending, nil
	}
	return pending[0], nil, nil
}

// ConfirmBotPendingAction 校验机器人写入权限、操作 pending 状态与 TTL 有效期后执行已挂起的高风险操作，
// 并将其流转为 confirmed 终态（防止重放重复执行）；已过期的操作自动标记为 expired。
func (s *Service) ConfirmBotPendingAction(ctx context.Context, b domain.BotInstance, sender, codeOrID string) (domain.BotPendingAction, string, error) {
	if !canBotWriteTools(b) {
		return domain.BotPendingAction{}, "", fmt.Errorf("当前机器人未开启写入权限，无法确认执行写操作")
	}
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BotPendingAction{}, "", err
	}
	act, multi, err := s.resolveSingleOrCodedPendingAction(ctx, store, b.ID, sender, codeOrID)
	if err != nil {
		return domain.BotPendingAction{}, "", err
	}
	if len(multi) > 1 {
		var lines []string
		lines = append(lines, fmt.Sprintf("当前存在 %d 项待确认操作，请指定编号确认（如 `/confirm %s`）：", len(multi), multi[0].ShortCode))
		for _, item := range multi {
			lines = append(lines, fmt.Sprintf("- **`%s`** %s（到期：%s）", item.ShortCode, item.TargetSummary, item.ExpiresAt.Local().Format("15:04")))
		}
		return domain.BotPendingAction{}, strings.Join(lines, "\n"), nil
	}
	if act.Status != "pending" {
		return act, "", fmt.Errorf("待确认操作 `%s` 当前状态为 `%s`，无法重复执行", act.ShortCode, act.Status)
	}
	if time.Now().UTC().After(act.ExpiresAt) {
		_, _ = store.ResolveBotPendingAction(ctx, act.ID, "expired", "已超过确认有效期")
		return act, "", fmt.Errorf("待确认操作 `%s` 已过期，请重新发起操作预览", act.ShortCode)
	}

	resultMD, execErr := s.executeConfirmedBotAction(ctx, act)
	if execErr != nil {
		return act, "", execErr
	}
	resolved, err := store.ResolveBotPendingAction(ctx, act.ID, "confirmed", resultMD)
	if err != nil {
		return act, resultMD, nil
	}
	return resolved, resultMD, nil
}

// CancelBotPendingAction 将指定或唯一的 pending 高风险操作作废为 canceled 终态，取消执行。
func (s *Service) CancelBotPendingAction(ctx context.Context, b domain.BotInstance, sender, codeOrID string) (domain.BotPendingAction, string, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.BotPendingAction{}, "", err
	}
	act, multi, err := s.resolveSingleOrCodedPendingAction(ctx, store, b.ID, sender, codeOrID)
	if err != nil {
		return domain.BotPendingAction{}, "", err
	}
	if len(multi) > 1 {
		var lines []string
		lines = append(lines, fmt.Sprintf("当前存在 %d 项待确认操作，请指定编号取消（如 `/cancel-action %s`）：", len(multi), multi[0].ShortCode))
		for _, item := range multi {
			lines = append(lines, fmt.Sprintf("- **`%s`** %s", item.ShortCode, item.TargetSummary))
		}
		return domain.BotPendingAction{}, strings.Join(lines, "\n"), nil
	}
	if act.Status != "pending" {
		return act, "", fmt.Errorf("操作 `%s` 当前状态为 `%s`，无需取消", act.ShortCode, act.Status)
	}
	resolved, err := store.ResolveBotPendingAction(ctx, act.ID, "canceled", "用户已取消")
	if err != nil {
		return act, "", err
	}
	if act.ActionType == "auto_triage_create_task" {
		var p autoTriageCreateTaskPayload
		if json.Unmarshal([]byte(act.PayloadJSON), &p) == nil {
			if p.SourceKind == "thread" && strings.TrimSpace(p.ThreadID) != "" {
				lockTrue := true
				_ = store.UpdateAgentThreadTriage(ctx, p.ThreadID, "ignored", p.ThreadFingerprint, &lockTrue)
			}
			if cid := strings.TrimSpace(p.CandidateID); cid != "" {
				s.markAutoLinkSettled("triage_ignore:" + cid)
			}
		}
		return resolved, fmt.Sprintf("已取消待确认操作 **`%s`**（%s），该线索已标记忽略不再重复提醒。", resolved.ShortCode, resolved.TargetSummary), nil
	}
	return resolved, fmt.Sprintf("已取消待确认操作 **`%s`**（%s）。", resolved.ShortCode, resolved.TargetSummary), nil
}

// executeConfirmedBotAction 按 ActionType 反序列化持久化载荷并调用对应的领域写方法完成真正落地。
func (s *Service) executeConfirmedBotAction(ctx context.Context, act domain.BotPendingAction) (string, error) {
	switch act.ActionType {
	case "auto_triage_create_task":
		var p autoTriageCreateTaskPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		store, _, err := s.requireStore()
		if err != nil {
			return "", err
		}
		openTasks, _ := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
		taskByID := make(map[string]domain.Task, len(openTasks))
		for _, tk := range openTasks {
			taskByID[tk.ID] = tk
		}
		tid, created, cerr := s.findOrCreateAutoTask(ctx, store, p.Title, p.ProductLine, &openTasks, taskByID)
		if cerr != nil {
			return "", fmt.Errorf("创建任务失败: %w", cerr)
		}
		var attachedNotes []string
		switch p.SourceKind {
		case "thread":
			if strings.TrimSpace(p.ThreadID) != "" {
				if err := store.LinkTaskAgentThread(ctx, tid, p.ThreadID); err == nil {
					_ = store.UpdateAgentThreadTriage(ctx, p.ThreadID, "linked", p.ThreadFingerprint, nil)
					attachedNotes = append(attachedNotes, fmt.Sprintf("已挂载对话「%s」", nonEmpty(p.ThreadTitle, p.ThreadID)))
				}
			}
		case "mr":
			if p.MR != nil {
				s.attachOrphanMRToTask(ctx, store, tid, *p.MR)
				attachedNotes = append(attachedNotes, fmt.Sprintf("已挂载 MR `%s`", p.MR.MRKey))
				_, _ = s.autoLinkTask(ctx, tid, true)
			}
		case "branch":
			if p.Branch != nil {
				if s.attachOrphanBranchToTask(ctx, store, tid, *p.Branch) {
					attachedNotes = append(attachedNotes, fmt.Sprintf("已绑定分支 `%s@%s`", p.Branch.RepoName, p.Branch.BranchName))
				}
				_, _ = s.autoLinkTask(ctx, tid, true)
			}
		}
		_, _ = s.SyncTaskDeterministicSubtasks(ctx, tid)
		verb := "已创建主任务"
		if !created {
			verb = "已复用同名活跃任务"
		}
		extra := ""
		if len(attachedNotes) > 0 {
			extra = "，" + strings.Join(attachedNotes, "、")
		}
		return fmt.Sprintf("已确认执行 **`%s`**：%s **%s**（`%s`）%s。", act.ShortCode, verb, p.Title, tid, extra), nil

	case "auto_enqueue_issue":
		var p autoEnqueueIssuePayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		det, err := s.EnqueueAutoRun(ctx, p.EnqueueSpec)
		if err != nil {
			return "", fmt.Errorf("自动执行入队失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：工单 **`%s`**（任务：**%s**）已加入自动执行队列（RunID：`%s` · 模板：`%s`）。", act.ShortCode, p.IssueKey, p.TaskTitle, det.Run.ID, det.Run.TemplateID), nil

	case "delete_task":
		var p deleteTaskActionPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if err := s.DeleteTask(ctx, p.TaskID); err != nil {
			return "", fmt.Errorf("删除任务失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：任务 **%s**（`%s`）及其关联记录已删除。", act.ShortCode, p.TaskTitle, p.TaskID), nil

	case "delete_progress":
		var p deleteProgressActionPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if err := s.DeleteProgress(ctx, p.TaskID, p.ProgressID); err != nil {
			return "", fmt.Errorf("删除进展记录失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已删除任务 **%s** 的进展记录「%s」（`%s`）。", act.ShortCode, p.TaskTitle, p.ProgressTitle, p.ProgressID), nil

	case "cancel_auto_run":
		var p cancelAutoRunActionPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		run, err := s.CancelAutoRun(ctx, p.RunID)
		if err != nil {
			return "", fmt.Errorf("取消自主执行失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：自主执行 `%s`（任务：**%s**）已取消，当前状态：`%s`。", act.ShortCode, run.ID, p.TaskTitle, run.Status), nil

	case "cancel_auto_run_batch":
		var p cancelAutoRunBatchActionPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		canceled, err := s.CancelAutoRunBatch(ctx, p.BatchID)
		if err != nil {
			return "", fmt.Errorf("取消批次运行失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：批次 `%s`（%s）已取消 %d 条运行记录。", act.ShortCode, p.BatchID, p.BatchTitle, canceled), nil

	case "cleanup_run_worktree":
		var p cleanupWorktreeActionPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		run, err := s.CleanupRunWorktree(ctx, p.RunID)
		if err != nil {
			return "", fmt.Errorf("清理 Worktree 失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已清理运行 `%s`（任务：**%s**）的 Worktree 现场（`%s`）。", act.ShortCode, run.ID, p.TaskTitle, p.WorktreePath), nil

	case "branch_action":
		var p branchActionConfirmPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		job, err := s.ExecuteBranchAction(ctx, p.JobID)
		if err != nil {
			return "", fmt.Errorf("执行分支操作失败: %w", err)
		}
		detail := strings.TrimSpace(job.Output)
		if job.ErrorMsg != "" {
			detail = "错误：" + job.ErrorMsg
		}
		if detail != "" {
			detail = "\n- 执行输出：" + truncateRunes(detail, 500)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：仓库 **%s** 分支操作 `%s`（目标分支：`%s`）当前状态：`%s`（JobID: `%s`）。%s",
			act.ShortCode, p.RepoName, p.Operation, p.TargetBranch, job.Status, job.ID, detail), nil

	case "overwrite_knowledge_doc":
		var p overwriteKnowledgeDocPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		saved, err := s.SaveKnowledgeDoc(ctx, p.KBID, p.RelPath, p.Content)
		if err != nil {
			return "", fmt.Errorf("覆写知识库文档失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已更新知识库 **%s** 中的文档 `%s`（%d 字节）。", act.ShortCode, p.KBName, saved.Doc.RelPath, saved.Doc.SizeBytes), nil

	case "delete_knowledge_base":
		var p deleteKnowledgeBasePayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if err := s.DeleteKnowledgeBase(ctx, p.KBID); err != nil {
			return "", fmt.Errorf("删除知识库失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已移除知识库 **%s**（`%s`）及其索引。", act.ShortCode, p.KBName, p.KBID), nil

	case "delete_report_config":
		var p deleteReportConfigPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if err := s.DeleteReportConfig(ctx, p.ConfigID); err != nil {
			return "", fmt.Errorf("删除报告配置失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已删除工作报告配置 **%s**（`%s`）。", act.ShortCode, p.Name, p.ConfigID), nil

	case "delete_report_snapshot":
		var p deleteReportSnapshotPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if err := s.DeleteReportSnapshot(ctx, p.SnapshotID); err != nil {
			return "", fmt.Errorf("删除报告快照失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已删除历史报告快照 **%s**（`%s`）。", act.ShortCode, p.Title, p.SnapshotID), nil

	case "disable_component":
		var p disableComponentPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		cfg := s.Config()
		switch components.Kind(p.Kind) {
		case components.KindMCPGateway:
			mcpCfg := cfg.Components.MCP
			mcpCfg.Enabled = false
			if _, err := s.UpdateComponentConfig(components.KindMCPGateway, ComponentConfigInput{MCP: &mcpCfg}); err != nil {
				return "", fmt.Errorf("停用 MCP 网关失败: %w", err)
			}
			return fmt.Sprintf("已确认执行 **`%s`**：已停用 MCP 网关组件。", act.ShortCode), nil
		case components.KindAutoRunner:
			runCfg := cfg.Components.Runner
			runCfg.Enabled = false
			if _, err := s.UpdateComponentConfig(components.KindAutoRunner, ComponentConfigInput{Runner: &runCfg}); err != nil {
				return "", fmt.Errorf("停用自主执行引擎失败: %w", err)
			}
			return fmt.Sprintf("已确认执行 **`%s`**：已停用自主执行引擎组件。", act.ShortCode), nil
		default:
			return "", fmt.Errorf("不支持停用组件类型 %q", p.Kind)
		}

	case "connection_risk":
		var p connectionRiskPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if p.Op == "delete" {
			if err := s.DeleteConnection(ctx, p.ConnectionID); err != nil {
				return "", fmt.Errorf("删除外部连接失败: %w", err)
			}
			return fmt.Sprintf("已确认执行 **`%s`**：已删除外部连接 **%s**（`%s`）。", act.ShortCode, p.Name, p.ConnectionID), nil
		}
		disabled := false
		if _, err := s.UpdateConnection(ctx, p.ConnectionID, UpdateConnectionInput{Enabled: &disabled}); err != nil {
			return "", fmt.Errorf("停用外部连接失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已停用外部连接 **%s**（`%s`）。", act.ShortCode, p.Name, p.ConnectionID), nil

	case "disable_llm_profile":
		var p disableLLMProfilePayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		disabled := false
		if _, err := s.UpdateLLMProfile(ctx, p.ProfileID, LLMProfileInput{Enabled: &disabled}); err != nil {
			return "", fmt.Errorf("停用 LLM 模型配置失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已停用 LLM 模型配置 **%s**（`%s`）。", act.ShortCode, p.Name, p.ProfileID), nil

	case "delete_bot_route":
		var p deleteBotRoutePayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if err := s.DeleteBotRoute(ctx, p.RouteID); err != nil {
			return "", fmt.Errorf("删除机器人路由失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已删除机器人定时/推送路由 **%s**（`%s`）。", act.ShortCode, p.Name, p.RouteID), nil

	case "delete_outbox_message":
		var p deleteOutboxPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if err := s.DeleteOutboxMessage(ctx, p.OutboxID); err != nil {
			return "", fmt.Errorf("删除发件箱记录失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已删除发件箱记录 **%s**（`%s`）。", act.ShortCode, p.Title, p.OutboxID), nil

	case "workflow_template_risk":
		var p workflowTemplateRiskPayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if p.Op == "reset" {
			tpl, err := s.ResetBuiltinWorkflowTemplate(ctx, p.TemplateID)
			if err != nil {
				return "", fmt.Errorf("重置工作流模板失败: %w", err)
			}
			return fmt.Sprintf("已确认执行 **`%s`**：已将内置工作流模板 **%s**（`%s`）恢复默认配置。", act.ShortCode, tpl.Name, tpl.ID), nil
		}
		if err := s.DeleteWorkflowTemplate(ctx, p.TemplateID); err != nil {
			return "", fmt.Errorf("删除工作流模板失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已删除工作流模板 **%s**（`%s`）。", act.ShortCode, p.Name, p.TemplateID), nil

	case "delete_pickup_rule":
		var p deletePickupRulePayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if err := s.DeleteAutoPickupRule(ctx, p.RuleID); err != nil {
			return "", fmt.Errorf("删除自动接单规则失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已删除自动接单规则 **%s**（`%s`）。", act.ShortCode, p.Name, p.RuleID), nil

	case "delete_repo_source":
		var p deleteRepoSourcePayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if err := s.DeleteRepoSource(ctx, p.SourceID); err != nil {
			return "", fmt.Errorf("删除代码仓库源失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已删除代码仓库源 **%s**（`%s`）。", act.ShortCode, p.Name, p.SourceID), nil

	case "delete_workstation_source":
		var p deleteWorkstationSourcePayload
		if err := json.Unmarshal([]byte(act.PayloadJSON), &p); err != nil {
			return "", fmt.Errorf("解析待确认载荷失败: %w", err)
		}
		if err := s.DeleteWorkstationSource(ctx, p.WorkstationID, p.SourceID); err != nil {
			return "", fmt.Errorf("删除工作站采集源失败: %w", err)
		}
		return fmt.Sprintf("已确认执行 **`%s`**：已删除工作站 `%s` 下的采集源 **%s**（`%s`）。", act.ShortCode, p.WorkstationID, p.Name, p.SourceID), nil

	default:
		return "", fmt.Errorf("不支持的待确认操作类型 %q", act.ActionType)
	}
}

func formatPendingActionPreview(act domain.BotPendingAction) map[string]any {
	return map[string]any{
		"requires_confirmation": true,
		"confirm_code":          act.ShortCode,
		"action_type":           act.ActionType,
		"target_summary":        act.TargetSummary,
		"expires_at":            act.ExpiresAt.Local().Format("2006-01-02 15:04"),
		"preview_md":            act.PreviewMD,
		"instruction":           fmt.Sprintf("高风险操作未立即执行，请将 preview_md 展示给用户并提示回复「确认 %s」或 `/confirm %s` 执行，或回复「取消 %s」作废。", act.ShortCode, act.ShortCode, act.ShortCode),
	}
}

func isPendingActionCode(tok string) bool {
	tok = strings.ToUpper(strings.TrimSpace(tok))
	if len(tok) < 2 || tok[0] != 'C' {
		return false
	}
	for i := 1; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return false
		}
	}
	return true
}

// parseChineseConfirmAction / parseChineseCancelAction 识别中文快捷确认与取消语句，
// 仅匹配明确意图或带合法 C# 编号的短句，避免将普通聊天句子误判为确认指令。
func parseChineseConfirmAction(text string) (string, bool) {
	t := strings.TrimSpace(text)
	switch t {
	case "确认", "确认执行", "确认操作":
		return "", true
	}
	for _, prefix := range []string{"确认执行", "确认操作", "确认"} {
		if strings.HasPrefix(t, prefix) {
			rest := strings.TrimSpace(strings.TrimPrefix(t, prefix))
			if isPendingActionCode(rest) {
				return strings.ToUpper(rest), true
			}
		}
	}
	return "", false
}

func parseChineseCancelAction(text string) (string, bool) {
	t := strings.TrimSpace(text)
	switch t {
	case "取消操作", "取消待确认":
		return "", true
	}
	for _, prefix := range []string{"取消操作", "取消待确认", "取消"} {
		if strings.HasPrefix(t, prefix) {
			rest := strings.TrimSpace(strings.TrimPrefix(t, prefix))
			if isPendingActionCode(rest) {
				return strings.ToUpper(rest), true
			}
		}
	}
	return "", false
}

