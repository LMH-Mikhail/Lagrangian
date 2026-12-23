// 本文件实现零手工工程活动自动归类与分流引擎（Auto-Triage）：扫描未归属的 AI 对话、
// 外部编排执行记录、本人孤立 MR 与特性分支，先经真实工单号确定性快路径直接绑定，
// 其余候选交由 LLM 按产品作用域输出归属决策并触发关联任务的提交回填与态势刷新。
// 关键不变量：已合并/关闭的历史 MR 严禁新建进行中任务；全量周期通过 autoTriageMu 防重入，
// 且非强制模式下对忽略项施加 24h 冷却并对单轮 AI 态势刷新设置数量上限。
package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/platform/textutil"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

const orphanCodeLookbackDays = 14
const triageIgnoreCooldownTTL = 24 * time.Hour

// AutoTriageCycleResult 记录单次自动归类周期中各类候选活动的评估数、归属数、新建任务数与刷新统计。
type AutoTriageCycleResult struct {
	ThreadsEvaluated        int      `json:"threads_evaluated"`
	OrphanMRsEvaluated      int      `json:"orphan_mrs_evaluated"`
	OrphanBranchesEvaluated int      `json:"orphan_branches_evaluated"`
	ExternalRunsEvaluated   int      `json:"external_runs_evaluated"`
	ThreadsLinked           int      `json:"threads_linked"`
	MRsLinked               int      `json:"mrs_linked"`
	BranchesLinked          int      `json:"branches_linked"`
	ExternalRunsLinked      int      `json:"external_runs_linked"`
	TasksCreated            int      `json:"tasks_created"`
	TaskSuggestionsSent     int      `json:"task_suggestions_sent"`
	SupportItemsRouted      int      `json:"support_items_routed"`
	NoiseIgnored            int      `json:"noise_ignored"`
	TasksRefreshed          int      `json:"tasks_refreshed"`
	Warnings                []string `json:"warnings,omitempty"`
}

type orphanMRCandidate struct {
	ID                 string
	ConnectionID       string
	RepoName           string
	RepoPath           string
	BranchName         string
	SourceBranchExists bool
	RemoteURL          string
	MRKey              string
	Title              string
	State              string
	WebURL             string
	UpdatedAt          string
}

type orphanBranchCandidate struct {
	ID            string
	ConnectionID  string
	RepoName      string
	RepoPath      string
	BranchName    string
	RemoteURL     string
	CommitSHA     string
	CommitSubject string
	CommitDate    string
}

type llmTriageDecision struct {
	CandidateID     string   `json:"candidate_id"`
	Action          string   `json:"action"` // "link_existing" | "create_deliverable" | "route_support_bucket" | "ignore_noise"
	TaskIDs         []string `json:"task_ids,omitempty"`
	NewTaskTitle    string   `json:"new_task_title,omitempty"`
	NewProductLine  string   `json:"new_product_line,omitempty"`
	SubtaskTitle    string   `json:"subtask_title,omitempty"`
	SubtaskCategory string   `json:"subtask_category,omitempty"`
	SubtaskStatus   string   `json:"subtask_status,omitempty"`
	SubtaskDetail   string   `json:"subtask_detail,omitempty"`
	Reason          string   `json:"reason,omitempty"`
}

type llmTriageResponse struct {
	Decisions []llmTriageDecision `json:"decisions"`
}

func computeThreadTriageFingerprint(th domain.AgentThread) string {
	raw := fmt.Sprintf("%s|%d|%d", th.ID, th.UpdatedAt.Unix(), th.MessageCount)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:6])
}

func (s *Service) triggerAutoTriageAsync() {
	s.mu.RLock()
	baseCtx := s.schedulerCtx
	cfg := s.cfg
	s.mu.RUnlock()
	if !cfg.AutoTriage.Enabled {
		return
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	go func() {
		tctx, cancel := context.WithTimeout(baseCtx, 4*time.Minute)
		defer cancel()
		if _, err := s.RunAutoTriageCycle(tctx, false); err != nil {
			log.Printf("[auto_triage] async cycle err: %v", err)
		}
	}()
}

// RunAutoTriageCycle 执行一轮完整自动归类：
// 1. 收集指纹有变化的近期 AI 对话、未关联外部执行记录与近 14 天孤立 MR/特性分支；
// 2. 优先按任务已关联的真实工单号执行确定性绑定（零 LLM 消耗）；
// 3. 剩余候选经 LLM 语义归类（关联既有任务 / 新建交付任务 / 路由排查桶 / 忽略噪声）；
// 4. 对新增代码活动的任务立即回填远端提交，并优先刷新受影响任务的确定性子任务与防抖态势快照。
// 当 force=false 且配置未启用或上一轮仍在运行时直接返回空结果。
func (s *Service) RunAutoTriageCycle(ctx context.Context, force bool) (AutoTriageCycleResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return AutoTriageCycleResult{}, err
	}
	if !cfg.AutoTriage.Enabled && !force {
		return AutoTriageCycleResult{}, nil
	}

	// 非阻塞防重入：避免同步高频触发与定时任务重叠执行重复调用 LLM。
	s.autoTriageMu.Lock()
	if s.autoTriageRunning {
		s.autoTriageMu.Unlock()
		return AutoTriageCycleResult{}, nil
	}
	s.autoTriageRunning = true
	s.autoTriageMu.Unlock()
	defer func() {
		s.autoTriageMu.Lock()
		s.autoTriageRunning = false
		s.autoTriageMu.Unlock()
	}()

	res := AutoTriageCycleResult{}
	openTasks, err := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	if err != nil {
		return res, err
	}
	// 搁置（paused）任务退出自动归类与 AI 态势刷新目标集，但保留在下方 allTasksForDedup 去重基线中，
	// 防止其已绑定的分支/MR 被误判为无归属活动。
	activeTasks := make([]domain.Task, 0, len(openTasks))
	taskByID := map[string]domain.Task{}
	for _, t := range openTasks {
		if cfg.IsPausedStatus(t.Status) {
			continue
		}
		activeTasks = append(activeTasks, t)
		taskByID[t.ID] = t
	}

	// Reconcile historical ignored/linked threads before collecting pending candidates.
	_, _ = store.ReconcileAgentThreadTriageStates(ctx)

	// 1. Collect candidate threads whose triage fingerprint changed
	recentThreads, terr := store.ListThreadsForAutoTriage(ctx, time.Now().AddDate(0, 0, -7), 30)
	if terr != nil {
		res.Warnings = append(res.Warnings, "查询待归类对话失败: "+terr.Error())
	}
	candThreads := make([]domain.AgentThread, 0)
	threadFP := map[string]string{}
	for _, th := range recentThreads {
		fp := computeThreadTriageFingerprint(th)
		if !force && th.TriageFingerprint == fp && th.TriageState != "pending" {
			continue
		}
		threadFP[th.ID] = fp
		candThreads = append(candThreads, th)
		if len(candThreads) >= 15 {
			break
		}
	}
	res.ThreadsEvaluated = len(candThreads)

	// 2. Collect unlinked recent external runs
	allExtRuns, _ := store.ListExternalRuns(ctx, storage.ExternalRunFilter{Limit: 40})
	candExtRuns := make([]domain.ExternalRun, 0)
	extCutoff := time.Now().AddDate(0, 0, -14)
	for _, er := range allExtRuns {
		if strings.TrimSpace(er.TaskID) != "" {
			continue
		}
		if !er.CreatedAt.IsZero() && er.CreatedAt.Before(extCutoff) {
			continue
		}
		candExtRuns = append(candExtRuns, er)
		if len(candExtRuns) >= 10 {
			break
		}
	}
	res.ExternalRunsEvaluated = len(candExtRuns)

	// 3. 收集本人近期未关联的 MR 与特性分支；去重基线包含已归档任务，避免已归档任务的历史 MR/分支被反复误判为孤立活动。
	allTasksForDedup, _ := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: true})
	if len(allTasksForDedup) == 0 {
		allTasksForDedup = activeTasks
	}
	rawCandMRs, rawCandBranches := s.collectOrphanCodeActivities(ctx, store, allTasksForDedup, 15, 20, force)

	affectedTaskIDs := map[string]bool{}
	codeChangedTaskIDs := map[string]bool{}

	// 3b. 确定性快路径：若孤立 MR 或分支命中某活跃任务已绑定的真实（非占位）工单号，直接归属，省去 LLM 推理开销与错配风险。
	issueKeyToTaskID := map[string]string{}
	for _, t := range activeTasks {
		if rls, err := store.ListRemoteLinks(ctx, t.ID); err == nil {
			for _, rl := range rls {
				if rl.RemoteKind != "issue" {
					continue
				}
				k := strings.ToUpper(strings.TrimSpace(rl.RemoteKey))
				if k != "" && !isPlaceholderIssueKey(k) {
					if _, exists := issueKeyToTaskID[k]; !exists {
						issueKeyToTaskID[k] = t.ID
					}
				}
			}
		}
	}
	matchTaskByIssueKey := func(texts ...string) string {
		if len(issueKeyToTaskID) == 0 {
			return ""
		}
		for k, tid := range issueKeyToTaskID {
			for _, txt := range texts {
				if branchContainsIssueKey(txt, k) {
					return tid
				}
			}
		}
		return ""
	}

	candMRs := make([]orphanMRCandidate, 0, len(rawCandMRs))
	for _, mr := range rawCandMRs {
		if tid := matchTaskByIssueKey(mr.BranchName, mr.Title); tid != "" {
			s.attachOrphanMRToTask(ctx, store, tid, mr)
			affectedTaskIDs[tid] = true
			codeChangedTaskIDs[tid] = true
			res.MRsLinked++
			continue
		}
		candMRs = append(candMRs, mr)
	}
	candBranches := make([]orphanBranchCandidate, 0, len(rawCandBranches))
	for _, br := range rawCandBranches {
		if tid := matchTaskByIssueKey(br.BranchName, br.CommitSubject); tid != "" {
			if s.attachOrphanBranchToTask(ctx, store, tid, br) {
				affectedTaskIDs[tid] = true
				codeChangedTaskIDs[tid] = true
				res.BranchesLinked++
			}
			continue
		}
		candBranches = append(candBranches, br)
	}
	res.OrphanMRsEvaluated = len(rawCandMRs)
	res.OrphanBranchesEvaluated = len(rawCandBranches)

	// 4. Semantic Triage via LLM when there are any pending candidates
	if len(candThreads) > 0 || len(candExtRuns) > 0 || len(candMRs) > 0 || len(candBranches) > 0 {
		decisions, triageErr := s.classifyCandidatesWithLLM(ctx, store, activeTasks, candThreads, candExtRuns, candMRs, candBranches)
		if triageErr != nil {
			res.Warnings = append(res.Warnings, "语义归类暂不可用: "+triageErr.Error())
		} else {
			threadByCand := map[string]domain.AgentThread{}
			for _, th := range candThreads {
				threadByCand["thread:"+th.ID] = th
			}
			extByCand := map[string]domain.ExternalRun{}
			for _, er := range candExtRuns {
				extByCand["extrun:"+er.ID] = er
			}
			mrByCand := map[string]orphanMRCandidate{}
			for _, mr := range candMRs {
				mrByCand[mr.ID] = mr
			}
			brByCand := map[string]orphanBranchCandidate{}
			for _, br := range candBranches {
				brByCand[br.ID] = br
			}

			ensureSupportTask := func() (string, error) {
				return s.resolveOrCreateSupportBucketTask(ctx, store, &activeTasks, taskByID)
			}
			newTaskPolicy := cfg.AutoTriage.EffectiveNewTaskPolicy()

			for _, dec := range decisions {
				cid := strings.TrimSpace(dec.CandidateID)
				action := strings.ToLower(strings.TrimSpace(dec.Action))
				if cid == "" {
					continue
				}

				switch {
				case strings.HasPrefix(cid, "thread:"):
					th, ok := threadByCand[cid]
					if !ok {
						continue
					}
					fp := threadFP[th.ID]
					switch action {
					case "link_existing":
						linkedAny := false
						for _, tid := range dec.TaskIDs {
							if _, exists := taskByID[tid]; !exists {
								continue
							}
							if err := store.LinkTaskAgentThread(ctx, tid, th.ID); err == nil {
								linkedAny = true
								affectedTaskIDs[tid] = true
							}
						}
						if linkedAny {
							_ = store.UpdateAgentThreadTriage(ctx, th.ID, "linked", fp, nil)
							res.ThreadsLinked++
						}
					case "create_deliverable":
						title := strings.TrimSpace(dec.NewTaskTitle)
						if title == "" {
							title = truncateRunes(th.Title, 80)
						}
						switch newTaskPolicy {
						case "auto":
							tid, created, cerr := s.findOrCreateAutoTask(ctx, store, title, dec.NewProductLine, &activeTasks, taskByID)
							if cerr == nil && tid != "" {
								if created {
									res.TasksCreated++
								}
								if err := store.LinkTaskAgentThread(ctx, tid, th.ID); err == nil {
									_ = store.UpdateAgentThreadTriage(ctx, th.ID, "linked", fp, nil)
									res.ThreadsLinked++
									affectedTaskIDs[tid] = true
								}
							}
						case "notify_confirm":
							staged, serr := s.stageAutoTriageCreateTaskConfirmation(ctx, store, cfg, autoTriageCreateTaskPayload{
								CandidateID:       cid,
								SourceKind:        "thread",
								Title:             title,
								ProductLine:       strings.TrimSpace(dec.NewProductLine),
								Reason:            strings.TrimSpace(dec.Reason),
								ThreadID:          th.ID,
								ThreadTitle:       strings.TrimSpace(th.Title),
								ThreadSource:      strings.TrimSpace(th.Source),
								ThreadFingerprint: fp,
							})
							if serr != nil {
								res.Warnings = append(res.Warnings, fmt.Sprintf("新建任务建议通知失败（%s）: %v", title, serr))
							} else {
								if staged {
									res.TaskSuggestionsSent++
								}
								_ = store.UpdateAgentThreadTriage(ctx, th.ID, "pending_confirm", fp, nil)
							}
						}
					case "route_support_bucket":
						if !cfg.AutoTriage.SupportBucketEnabled {
							continue
						}
						supID, serr := ensureSupportTask()
						if serr == nil && supID != "" {
							_ = store.LinkTaskAgentThread(ctx, supID, th.ID)
							stTitle := strings.TrimSpace(dec.SubtaskTitle)
							if stTitle == "" {
								stTitle = truncateRunes(th.Title, 90)
							}
							_, _, _ = store.UpsertAutoTaskSubtask(ctx, domain.TaskSubtask{
								TaskID:   supID,
								DedupKey: "thread:" + th.ID,
								Title:    stTitle,
								Category: "investigation",
								Status:   normalizeSubtaskStatus(nonEmpty(dec.SubtaskStatus, "in_progress")),
								Detail:   truncateRunes(nonEmpty(dec.SubtaskDetail, dec.Reason), 220),
								Source:   "auto_ai",
								SourceRef: map[string]string{
									"kind":      "thread",
									"thread_id": th.ID,
									"source":    th.Source,
								},
								SortOrder: 45,
							})
							_ = store.UpdateAgentThreadTriage(ctx, th.ID, "support_bucket", fp, nil)
							res.SupportItemsRouted++
							affectedTaskIDs[supID] = true
						}
					case "ignore_noise":
						if cfg.AutoTriage.AutoIgnoreNoise {
							_ = store.UpdateAgentThreadTriage(ctx, th.ID, "ignored", fp, nil)
							res.NoiseIgnored++
						}
					}

				case strings.HasPrefix(cid, "mr:"):
					mr, ok := mrByCand[cid]
					if !ok {
						continue
					}
					if action == "ignore_noise" {
						if cfg.AutoTriage.AutoIgnoreNoise {
							s.markAutoLinkSettled("triage_ignore:" + cid)
							res.NoiseIgnored++
						}
						continue
					}
					var targetIDs []string
					switch action {
					case "link_existing":
						for _, tid := range dec.TaskIDs {
							if _, exists := taskByID[tid]; exists {
								targetIDs = append(targetIDs, tid)
							}
						}
					case "create_deliverable":
						// 防御红线：已合入或关闭的历史 MR（如原任务已归档）绝不允许据此新建进行中任务，强制转入冷却忽略。
						if strings.EqualFold(mr.State, "merged") || strings.EqualFold(mr.State, "closed") {
							s.markAutoLinkSettled("triage_ignore:" + cid)
							res.NoiseIgnored++
							continue
						}
						title := strings.TrimSpace(dec.NewTaskTitle)
						if title == "" {
							title = truncateRunes(mr.Title, 80)
						}
						switch newTaskPolicy {
						case "auto":
							if tid, created, cerr := s.findOrCreateAutoTask(ctx, store, title, dec.NewProductLine, &activeTasks, taskByID); cerr == nil && tid != "" {
								if created {
									res.TasksCreated++
								}
								targetIDs = append(targetIDs, tid)
							}
						case "notify_confirm":
							mrCopy := mr
							staged, serr := s.stageAutoTriageCreateTaskConfirmation(ctx, store, cfg, autoTriageCreateTaskPayload{
								CandidateID: cid,
								SourceKind:  "mr",
								Title:       title,
								ProductLine: strings.TrimSpace(dec.NewProductLine),
								Reason:      strings.TrimSpace(dec.Reason),
								MR:          &mrCopy,
							})
							if serr != nil {
								res.Warnings = append(res.Warnings, fmt.Sprintf("新建任务建议通知失败（%s）: %v", title, serr))
							} else if staged {
								res.TaskSuggestionsSent++
							}
						}
					}
					for _, tid := range targetIDs {
						s.attachOrphanMRToTask(ctx, store, tid, mr)
						affectedTaskIDs[tid] = true
						codeChangedTaskIDs[tid] = true
						res.MRsLinked++
					}

				case strings.HasPrefix(cid, "branch:"):
					br, ok := brByCand[cid]
					if !ok {
						continue
					}
					if action == "ignore_noise" {
						if cfg.AutoTriage.AutoIgnoreNoise {
							s.markAutoLinkSettled("triage_ignore:" + cid)
							res.NoiseIgnored++
						}
						continue
					}
					var targetIDs []string
					switch action {
					case "link_existing":
						for _, tid := range dec.TaskIDs {
							if _, exists := taskByID[tid]; exists {
								targetIDs = append(targetIDs, tid)
							}
						}
					case "create_deliverable":
						title := strings.TrimSpace(dec.NewTaskTitle)
						if title == "" {
							title = truncateRunes(nonEmpty(br.CommitSubject, br.RepoName+":"+br.BranchName), 80)
						}
						switch newTaskPolicy {
						case "auto":
							if tid, created, cerr := s.findOrCreateAutoTask(ctx, store, title, dec.NewProductLine, &activeTasks, taskByID); cerr == nil && tid != "" {
								if created {
									res.TasksCreated++
								}
								targetIDs = append(targetIDs, tid)
							}
						case "notify_confirm":
							brCopy := br
							staged, serr := s.stageAutoTriageCreateTaskConfirmation(ctx, store, cfg, autoTriageCreateTaskPayload{
								CandidateID: cid,
								SourceKind:  "branch",
								Title:       title,
								ProductLine: strings.TrimSpace(dec.NewProductLine),
								Reason:      strings.TrimSpace(dec.Reason),
								Branch:      &brCopy,
							})
							if serr != nil {
								res.Warnings = append(res.Warnings, fmt.Sprintf("新建任务建议通知失败（%s）: %v", title, serr))
							} else if staged {
								res.TaskSuggestionsSent++
							}
						}
					}
					for _, tid := range targetIDs {
						if s.attachOrphanBranchToTask(ctx, store, tid, br) {
							affectedTaskIDs[tid] = true
							codeChangedTaskIDs[tid] = true
							res.BranchesLinked++
						}
					}

				case strings.HasPrefix(cid, "extrun:"):
					er, ok := extByCand[cid]
					if !ok {
						continue
					}
					switch action {
					case "link_existing":
						for _, tid := range dec.TaskIDs {
							if _, exists := taskByID[tid]; !exists {
								continue
							}
							if _, lerr := store.LinkExternalRunTask(ctx, er.ID, tid, "auto"); lerr == nil {
								res.ExternalRunsLinked++
								affectedTaskIDs[tid] = true
							}
							break
						}
					case "route_support_bucket":
						if cfg.AutoTriage.SupportBucketEnabled {
							if supID, serr := ensureSupportTask(); serr == nil && supID != "" {
								if _, lerr := store.LinkExternalRunTask(ctx, er.ID, supID, "auto"); lerr == nil {
									res.SupportItemsRouted++
									affectedTaskIDs[supID] = true
								}
							}
						}
					}
				}
			}
		}
	}

	// 4b. Immediately backfill remote commits/MRs for tasks that just gained newly bound MRs or branches
	for tid := range codeChangedTaskIDs {
		if ctx.Err() != nil {
			break
		}
		if _, err := s.autoLinkTask(ctx, tid, true); err != nil {
			log.Printf("[auto_triage] backfill autoLinkTask(%s) failed: %v", tid, err)
		}
	}

	// 5. 刷新全量活跃任务的确定性子任务与防抖态势快照；本轮有新归属活动的任务排在队首以保证立即可见。
	ordered := make([]domain.Task, 0, len(activeTasks))
	for _, t := range activeTasks {
		if affectedTaskIDs[t.ID] {
			ordered = append(ordered, t)
		}
	}
	for _, t := range activeTasks {
		if !affectedTaskIDs[t.ID] {
			ordered = append(ordered, t)
		}
	}

	refreshedAI := 0
	for _, t := range ordered {
		if ctx.Err() != nil {
			break
		}
		_, _ = s.SyncTaskDeterministicSubtasks(ctx, t.ID)
		// 非强制模式下单轮最多触发 6 次 AI 态势刷新，防止待办任务较多时单周期耗时过长。
		if !force && refreshedAI >= 6 {
			continue
		}
		r, rerr := s.RefreshTaskLiveState(ctx, t.ID, RefreshLiveStateOptions{
			Force:  force,
			Reason: "auto_triage",
		})
		if rerr != nil {
			continue
		}
		if !r.Skipped {
			res.TasksRefreshed++
			if r.UsedAI {
				refreshedAI++
			}
		}
	}

	if res.ThreadsLinked > 0 || res.MRsLinked > 0 || res.BranchesLinked > 0 || res.TasksCreated > 0 || res.TasksRefreshed > 0 {
		log.Printf("[auto_triage] threads_linked=%d mrs_linked=%d branches_linked=%d ext_linked=%d tasks_created=%d support=%d noise=%d refreshed=%d",
			res.ThreadsLinked, res.MRsLinked, res.BranchesLinked, res.ExternalRunsLinked, res.TasksCreated, res.SupportItemsRouted, res.NoiseIgnored, res.TasksRefreshed)
	}
	return res, nil
}

func parseFlexibleTimestamp(raw string) (time.Time, bool) {
	return textutil.ParseFlexibleTime(raw)
}

func parseMRProjectAndRef(rawID string) (projSlug, mrRef string) {
	s := strings.TrimSpace(rawID)
	if s == "" {
		return "", ""
	}
	idx := strings.LastIndexAny(s, "!#")
	if idx < 0 {
		return "", "!" + s
	}
	return strings.Trim(strings.TrimSpace(s[:idx]), "/"), strings.TrimSpace(s[idx:])
}

func isMergeRequestKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "merge_request", "mr", "pr":
		return true
	default:
		return false
	}
}

func (s *Service) collectOrphanCodeActivities(
	ctx context.Context,
	store *storage.Store,
	allTasks []domain.Task,
	maxMRs int,
	maxBranches int,
	force bool,
) ([]orphanMRCandidate, []orphanBranchCandidate) {
	conns, err := store.ListConnections(ctx, "code_host")
	if err != nil || len(conns) == 0 {
		return nil, nil
	}
	allWRs, _ := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})
	reposByConn := map[string][]domain.WorkspaceRepo{}
	for _, w := range allWRs {
		if w.SourceMode == "remote_host" && w.ConnectionID != "" {
			reposByConn[w.ConnectionID] = append(reposByConn[w.ConnectionID], w)
		}
	}

	// Build set of already bound (repo, branch) and already linked MR keys across ALL tasks (active + archived)
	boundBranches := map[string]bool{}
	linkedMRKeys := map[string]bool{}
	for _, t := range allTasks {
		if rbs, err := store.ListRepoBindings(ctx, t.ID); err == nil {
			for _, rb := range rbs {
				br := strings.TrimSpace(rb.BranchName)
				if br == "" {
					continue
				}
				if rn := strings.ToLower(strings.TrimSpace(rb.RepoName)); rn != "" {
					boundBranches[rn+"|"+br] = true
				}
				if rp := strings.ToLower(strings.TrimSpace(rb.RepoPath)); rp != "" {
					boundBranches[rp+"|"+br] = true
				}
			}
		}
		if rls, err := store.ListRemoteLinks(ctx, t.ID); err == nil {
			for _, rl := range rls {
				if !isMergeRequestKind(rl.RemoteKind) {
					continue
				}
				if k := strings.ToLower(strings.TrimSpace(rl.RemoteKey)); k != "" {
					linkedMRKeys[k] = true
					if slug, ref := parseMRProjectAndRef(k); slug != "" && ref != "" {
						linkedMRKeys[strings.ToLower(filepath.Base(slug))+ref] = true
					}
				}
				if u := strings.ToLower(strings.TrimSpace(rl.WebURL)); u != "" {
					linkedMRKeys[u] = true
				}
			}
		}
	}

	cfg := s.Config()
	cutoff := time.Now().AddDate(0, 0, -orphanCodeLookbackDays)

	mrOut := make([]orphanMRCandidate, 0, maxMRs)
	seenMR := map[string]bool{}
	mrCoveredBranches := map[string]bool{}

	branchCandidates := make([]orphanBranchCandidate, 0, maxBranches*2)
	var branchMu sync.Mutex

	for _, conn := range conns {
		if !conn.Enabled || ctx.Err() != nil {
			continue
		}
		curUser, ok := s.resolveCodeHostCurrentUser(ctx, conn)
		if !ok {
			continue
		}
		repos := reposByConn[conn.ID]
		repoBySlug := map[string]domain.WorkspaceRepo{}
		repoByName := map[string]domain.WorkspaceRepo{}
		remoteBranchSet := map[string]map[string]bool{}
		for _, w := range repos {
			slug := remoteRepoProjectSlug(w)
			if slug != "" {
				lowSlug := strings.ToLower(slug)
				repoBySlug[lowSlug] = w
				bs := map[string]bool{}
				for _, b := range w.RemoteBranches {
					if clean := strings.TrimSpace(b); clean != "" {
						bs[clean] = true
					}
				}
				remoteBranchSet[lowSlug] = bs
			}
			if rn := strings.ToLower(strings.TrimSpace(w.Name)); rn != "" {
				repoByName[rn] = w
			}
		}

		client, cerr := s.openCodeHost(ctx, conn)
		if cerr != nil {
			continue
		}

		// Part A: Fast global self-authored MR query (opened + recent merged within 14d).
		// Handles merged MRs whose source branch was already deleted on merge without creating dead branch bindings.
		for _, mrState := range []string{"opened", "merged"} {
			if len(mrOut) >= maxMRs || ctx.Err() != nil {
				break
			}
			qCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
			mrs, merr := client.QueryMergeRequests(qCtx, "", "created_by_me", mrState, "", 30)
			cancel()
			if merr != nil {
				continue
			}
			for _, mr := range mrs {
				if len(mrOut) >= maxMRs {
					break
				}
				if strings.TrimSpace(mr.AuthorUsername) != "" || strings.TrimSpace(mr.AuthorName) != "" {
					if !matchesCodeHostIdentity(curUser, conn.Username, cfg.Git.AuthorAliases, mr.AuthorUsername, mr.AuthorName) {
						continue
					}
				}
				stateLow := strings.ToLower(strings.TrimSpace(mr.State))
				if stateLow == "" {
					stateLow = mrState
				}
				if stateLow == "merged" {
					if ut, ok := parseFlexibleTimestamp(mr.UpdatedAt); ok && ut.Before(cutoff) {
						continue
					}
				}

				slug, mrRef := parseMRProjectAndRef(mr.ID)
				if mrRef == "" {
					continue
				}
				var matchedRepo domain.WorkspaceRepo
				hasRepo := false
				if slug != "" {
					if w, exists := repoBySlug[strings.ToLower(slug)]; exists {
						matchedRepo, hasRepo = w, true
					}
				}
				if !hasRepo && slug != "" {
					if w, exists := repoByName[strings.ToLower(filepath.Base(slug))]; exists {
						matchedRepo, hasRepo = w, true
					}
				}
				repoName := strings.TrimSpace(matchedRepo.Name)
				repoSlug := slug
				if hasRepo {
					if s2 := remoteRepoProjectSlug(matchedRepo); s2 != "" {
						repoSlug = s2
					}
				}
				if repoName == "" && repoSlug != "" {
					repoName = filepath.Base(repoSlug)
				}
				if repoName == "" {
					continue
				}

				canonicalKey := repoName + mrRef
				if repoSlug != "" {
					canonicalKey = repoSlug + mrRef
				}
				shortKey := repoName + mrRef
				if linkedMRKeys[strings.ToLower(canonicalKey)] || linkedMRKeys[strings.ToLower(shortKey)] {
					continue
				}
				if u := strings.ToLower(strings.TrimSpace(mr.WebURL)); u != "" && linkedMRKeys[u] {
					continue
				}

				sb := strings.TrimSpace(mr.SourceBranch)
				defaultBr := matchedRepo.Branch
				if sb != "" && isPublicOrBaseBranch(sb, defaultBr, cfg.Git.BaseBranchPatterns...) {
					sb = ""
				}
				// 若打开中的 MR 源分支已绑定到任务，交由 AutoLink 确定性发现即可，无需进入 LLM 归类队列。
				if stateLow == "opened" && sb != "" {
					if boundBranches[strings.ToLower(repoName)+"|"+sb] || (repoSlug != "" && boundBranches[strings.ToLower(repoSlug)+"|"+sb]) {
						continue
					}
				}

				candID := "mr:" + strings.ToLower(canonicalKey)
				if seenMR[candID] {
					continue
				}
				if !force && (s.isAutoLinkSettled("triage_ignore:"+candID, triageIgnoreCooldownTTL) ||
					s.isAutoLinkSettled("triage_notify:"+candID, 6*time.Hour)) {
					continue
				}
				seenMR[candID] = true

				// 仅当远端仍存在该源分支时才允许顺带创建 RepoBinding，防止为「合入即删分支」的历史 MR 生成死分支绑定。
				sourceExists := false
				if sb != "" {
					if stateLow == "opened" || stateLow == "open" {
						sourceExists = true
					} else if repoSlug != "" {
						sourceExists = remoteBranchSet[strings.ToLower(repoSlug)][sb]
					}
					mrCoveredBranches[strings.ToLower(repoName)+"|"+sb] = true
					if repoSlug != "" {
						mrCoveredBranches[strings.ToLower(repoSlug)+"|"+sb] = true
					}
				}

				mrOut = append(mrOut, orphanMRCandidate{
					ID:                 candID,
					ConnectionID:       conn.ID,
					RepoName:           repoName,
					RepoPath:           repoSlug,
					BranchName:         sb,
					SourceBranchExists: sourceExists,
					RemoteURL:          matchedRepo.RemoteURL,
					MRKey:              canonicalKey,
					Title:              mr.Title,
					State:              stateLow,
					WebURL:             mr.WebURL,
					UpdatedAt:          mr.UpdatedAt,
				})
			}
		}

		// Part B: Discover recent self-authored feature branches across remote_host repos (even without any MR yet).
		if maxBranches > 0 && len(repos) > 0 && ctx.Err() == nil {
			sem := make(chan struct{}, 6)
			var wg sync.WaitGroup
			for _, w := range repos {
				if ctx.Err() != nil {
					break
				}
				slug := remoteRepoProjectSlug(w)
				if slug == "" {
					continue
				}
				wCopy, slugCopy := w, slug
				wg.Add(1)
				sem <- struct{}{}
				go func() {
					defer wg.Done()
					defer func() { <-sem }()
					if ctx.Err() != nil {
						return
					}
					bCtx, bCancel := context.WithTimeout(ctx, 6*time.Second)
					defer bCancel()
					branches, berr := client.QueryBranches(bCtx, slugCopy, components.BranchQueryOptions{
						Limit: 25,
						Sort:  "updated_desc",
					})
					if berr != nil {
						return
					}
					rnLow := strings.ToLower(strings.TrimSpace(wCopy.Name))
					slugLow := strings.ToLower(slugCopy)
					localHits := make([]orphanBranchCandidate, 0)
					for _, b := range branches {
						brName := strings.TrimSpace(b.Name)
						if brName == "" || b.Default || isPublicOrBaseBranch(brName, wCopy.Branch, cfg.Git.BaseBranchPatterns...) {
							continue
						}
						if !matchesCodeHostIdentity(curUser, conn.Username, cfg.Git.AuthorAliases, b.AuthorEmail, b.AuthorName, b.CommitterEmail, b.CommitterName) {
							continue
						}
						if dt, ok := parseFlexibleTimestamp(b.CommitDate); ok && dt.Before(cutoff) {
							continue
						}
						if boundBranches[rnLow+"|"+brName] || boundBranches[slugLow+"|"+brName] {
							continue
						}
						if mrCoveredBranches[rnLow+"|"+brName] || mrCoveredBranches[slugLow+"|"+brName] {
							continue
						}
						candID := "branch:" + slugLow + "|" + brName
						if !force && (s.isAutoLinkSettled("triage_ignore:"+candID, triageIgnoreCooldownTTL) ||
							s.isAutoLinkSettled("triage_notify:"+candID, 6*time.Hour)) {
							continue
						}
						localHits = append(localHits, orphanBranchCandidate{
							ID:            candID,
							ConnectionID:  conn.ID,
							RepoName:      wCopy.Name,
							RepoPath:      slugCopy,
							BranchName:    brName,
							RemoteURL:     wCopy.RemoteURL,
							CommitSHA:     b.CommitSHA,
							CommitSubject: b.CommitSubject,
							CommitDate:    b.CommitDate,
						})
					}
					if len(localHits) > 0 {
						branchMu.Lock()
						branchCandidates = append(branchCandidates, localHits...)
						branchMu.Unlock()
					}
				}()
			}
			wg.Wait()
		}
	}

	sort.Slice(branchCandidates, func(i, j int) bool {
		return branchCandidates[i].CommitDate > branchCandidates[j].CommitDate
	})
	if maxBranches > 0 && len(branchCandidates) > maxBranches {
		branchCandidates = branchCandidates[:maxBranches]
	}

	return mrOut, branchCandidates
}

func (s *Service) attachOrphanBranchToTask(ctx context.Context, store *storage.Store, taskID string, br orphanBranchCandidate) bool {
	if strings.TrimSpace(br.BranchName) == "" {
		return false
	}
	existing, _ := store.ListRepoBindings(ctx, taskID)
	for _, rb := range existing {
		if (strings.EqualFold(rb.RepoName, br.RepoName) || (br.RepoPath != "" && strings.EqualFold(rb.RepoPath, br.RepoPath))) &&
			rb.BranchName == br.BranchName {
			return false
		}
	}
	_, err := store.CreateRepoBinding(ctx, domain.RepoBinding{
		ID:         uuid.NewString(),
		TaskID:     taskID,
		RepoName:   br.RepoName,
		RepoPath:   br.RepoPath,
		BranchName: br.BranchName,
		RemoteURL:  br.RemoteURL,
		CreatedAt:  time.Now().UTC(),
	})
	return err == nil
}

func (s *Service) attachOrphanMRToTask(ctx context.Context, store *storage.Store, taskID string, mr orphanMRCandidate) {
	now := time.Now().UTC()
	if mr.BranchName != "" && mr.SourceBranchExists {
		existing, _ := store.ListRepoBindings(ctx, taskID)
		found := false
		for _, rb := range existing {
			if (strings.EqualFold(rb.RepoName, mr.RepoName) || (mr.RepoPath != "" && strings.EqualFold(rb.RepoPath, mr.RepoPath))) &&
				rb.BranchName == mr.BranchName {
				found = true
				break
			}
		}
		if !found {
			_, _ = store.CreateRepoBinding(ctx, domain.RepoBinding{
				ID:         uuid.NewString(),
				TaskID:     taskID,
				RepoName:   mr.RepoName,
				RepoPath:   mr.RepoPath,
				BranchName: mr.BranchName,
				RemoteURL:  mr.RemoteURL,
				CreatedAt:  now,
			})
		}
	}
	_, _ = store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:             uuid.NewString(),
		TaskID:         taskID,
		ConnectionID:   mr.ConnectionID,
		RemoteKind:     "merge_request",
		RemoteKey:      mr.MRKey,
		Title:          mr.Title,
		RemoteState:    mr.State,
		StateCategory:  normalizeMRStateCategory(mr.State),
		StateChangedAt: now,
		WebURL:         mr.WebURL,
		SyncedAt:       now,
		CreatedAt:      now,
	})
}

func (s *Service) findOrCreateAutoTask(
	ctx context.Context,
	store *storage.Store,
	title, productLine string,
	activeTasks *[]domain.Task,
	taskByID map[string]domain.Task,
) (string, bool, error) {
	cleanTitle := strings.TrimSpace(title)
	if cleanTitle == "" {
		return "", false, fmt.Errorf("empty title")
	}
	// Deduplicate against existing active tasks by case-insensitive exact title
	for _, t := range *activeTasks {
		if strings.EqualFold(strings.TrimSpace(t.Title), cleanTitle) {
			return t.ID, false, nil
		}
	}
	pl := strings.TrimSpace(productLine)
	if pl == "" {
		sc, _ := extractScopePrefixAndVersion(cleanTitle, "")
		if sc != "" {
			pl = strings.ToUpper(sc)
		}
	}
	now := time.Now().UTC()
	created, err := store.CreateTask(ctx, domain.Task{
		ID:          "task-" + now.Format("20060102-150405") + "-" + uuid.NewString()[:6],
		Title:       truncateRunes(cleanTitle, 100),
		Status:      "in_progress",
		Priority:    "medium",
		ProductLine: pl,
		Tags:        []string{"auto"},
		AutoManaged: true,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	if err != nil {
		return "", false, err
	}
	*activeTasks = append(*activeTasks, created)
	taskByID[created.ID] = created
	return created.ID, true, nil
}

// stageAutoTriageCreateTaskConfirmation 在自动分诊判定某条未归属线索需要新增主任务时，
// 持久化一条可确认/可取消的 BotPendingAction 并通过机器人主动推送，避免直接落库误建任务。
func (s *Service) stageAutoTriageCreateTaskConfirmation(
	ctx context.Context,
	store *storage.Store,
	cfg config.Config,
	payload autoTriageCreateTaskPayload,
) (bool, error) {
	cid := strings.TrimSpace(payload.CandidateID)
	if cid == "" {
		return false, nil
	}
	if s.isAutoLinkSettled("triage_notify:"+cid, 6*time.Hour) {
		return false, nil
	}
	bots, err := store.ListBotInstances(ctx)
	if err != nil {
		return false, err
	}
	notifyRole := strings.TrimSpace(cfg.Components.Runner.NotifyBotRole)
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
		if notifyRole != "" && botHasAnyRole(b, notifyRole) && targetBot == nil {
			targetBot = &b
			continue
		}
		if targetBot == nil {
			targetBot = &b
		}
	}
	if targetBot == nil {
		return false, nil
	}

	// 数据库级去重：同一线索若处于 pending、已确认、已取消或近 7 天内已过期，均不重复刷屏推送。
	existing, _ := store.ListBotPendingActions(ctx, targetBot.ID, proactiveBotSenderKey, "", 100)
	now := time.Now().UTC()
	for _, pa := range existing {
		if pa.ActionType != "auto_triage_create_task" {
			continue
		}
		var prev autoTriageCreateTaskPayload
		if json.Unmarshal([]byte(pa.PayloadJSON), &prev) != nil {
			continue
		}
		if strings.TrimSpace(prev.CandidateID) != cid {
			continue
		}
		switch pa.Status {
		case "pending", "canceled", "confirmed":
			return false, nil
		case "expired":
			if now.Sub(pa.CreatedAt) < 7*24*time.Hour {
				return false, nil
			}
		}
	}

	payload.Title = truncateRunes(strings.TrimSpace(payload.Title), 100)
	if payload.Title == "" {
		payload.Title = cid
	}
	rawPayloadBytes, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}

	sourceLabel := "未归属活动"
	sourceDetail := cid
	switch payload.SourceKind {
	case "thread":
		sourceLabel = "AI 对话"
		if payload.ThreadSource != "" {
			sourceDetail = fmt.Sprintf("[%s] %s", payload.ThreadSource, nonEmpty(payload.ThreadTitle, payload.ThreadID))
		} else {
			sourceDetail = nonEmpty(payload.ThreadTitle, payload.ThreadID)
		}
	case "mr":
		sourceLabel = "代码合并请求（MR）"
		if payload.MR != nil {
			if strings.TrimSpace(payload.MR.WebURL) != "" {
				sourceDetail = fmt.Sprintf("[%s](%s) %s", payload.MR.MRKey, payload.MR.WebURL, payload.MR.Title)
			} else {
				sourceDetail = fmt.Sprintf("`%s` %s", payload.MR.MRKey, payload.MR.Title)
			}
		}
	case "branch":
		sourceLabel = "代码分支"
		if payload.Branch != nil {
			sourceDetail = fmt.Sprintf("`%s@%s` %s", payload.Branch.RepoName, payload.Branch.BranchName, truncateRunes(payload.Branch.CommitSubject, 60))
		}
	}

	summary := fmt.Sprintf("新建任务「%s」（来源：%s）", payload.Title, sourceLabel)
	act, err := store.CreateBotPendingAction(ctx, domain.BotPendingAction{
		BotID:         targetBot.ID,
		SenderID:      proactiveBotSenderKey,
		ActionType:    "auto_triage_create_task",
		TargetSummary: summary,
		PayloadJSON:   string(rawPayloadBytes),
		PreviewMD:     summary,
		Status:        "pending",
		ExpiresAt:     now.Add(proactiveActionTTL),
		CreatedAt:     now,
	})
	if err != nil {
		return false, err
	}

	var b strings.Builder
	b.WriteString("### 发现疑似新任务（待确认创建）\n\n")
	b.WriteString(fmt.Sprintf("- **确认编号**：`%s`（24 小时内有效）\n", act.ShortCode))
	b.WriteString(fmt.Sprintf("- **建议任务标题**：%s\n", payload.Title))
	if payload.ProductLine != "" {
		b.WriteString(fmt.Sprintf("- **建议产品线**：`%s`\n", payload.ProductLine))
	}
	b.WriteString(fmt.Sprintf("- **来源线索（%s）**：%s\n", sourceLabel, sourceDetail))
	if payload.Reason != "" {
		b.WriteString(fmt.Sprintf("- **判定理由**：%s\n", truncateRunes(payload.Reason, 180)))
	}
	b.WriteString(fmt.Sprintf(
		"\n回复 **`确认 %s`** 自动新建任务并挂载该线索；回复 **`取消 %s`** 忽略并不再提醒；也可直接告诉我改名或挂载到指定已有任务。",
		act.ShortCode, act.ShortCode,
	))

	cardFields := []domain.BotCardField{
		{Key: "来源", Value: sourceLabel},
	}
	if payload.ProductLine != "" {
		cardFields = append(cardFields, domain.BotCardField{Key: "产品线", Value: payload.ProductLine})
	}
	cardQuote := sourceDetail
	if payload.Reason != "" {
		cardQuote = fmt.Sprintf("线索：%s\n理由：%s\n也可直接发消息改名或挂载到指定已有任务。", sourceDetail, truncateRunes(payload.Reason, 180))
	} else {
		cardQuote = fmt.Sprintf("线索：%s\n也可直接发消息改名或挂载到指定已有任务。", sourceDetail)
	}
	card := buildPendingActionInteractiveCard(
		act,
		fmt.Sprintf("建议新建任务 · %s", act.ShortCode),
		payload.Title,
		"检测到尚未归属的工作线索，是否新建主任务并自动挂载？",
		"线索与判定理由（点按钮或直接发消息）",
		cardQuote,
		cardFields,
		"确认新建",
		"忽略不再提醒",
	)

	dedupeKey := fmt.Sprintf("auto-triage:create-task:%s:%s", targetBot.ID, cid)
	if _, qerr := s.EnqueueOutboxCardForBot(
		ctx,
		targetBot.ID,
		"task_entry",
		"",
		fmt.Sprintf("疑似新任务待确认 · %s [%s]", truncateRunes(payload.Title, 32), act.ShortCode),
		b.String(),
		&card,
		dedupeKey,
	); qerr != nil {
		return false, qerr
	}
	s.markAutoLinkSettled("triage_notify:" + cid)
	go func() {
		_, _ = s.FlushOutbox(context.Background())
	}()
	return true, nil
}

func (s *Service) resolveOrCreateSupportBucketTask(
	ctx context.Context,
	store *storage.Store,
	activeTasks *[]domain.Task,
	taskByID map[string]domain.Task,
) (string, error) {
	cfg := s.Config().AutoTriage
	if cfg.SupportBucketTaskID != "" {
		if _, ok := taskByID[cfg.SupportBucketTaskID]; ok {
			return cfg.SupportBucketTaskID, nil
		}
		if t, err := store.GetTask(ctx, cfg.SupportBucketTaskID); err == nil && !t.Archived {
			*activeTasks = append(*activeTasks, t)
			taskByID[t.ID] = t
			return t.ID, nil
		}
	}
	bucketTitle := strings.TrimSpace(cfg.SupportBucketTitle)
	if bucketTitle == "" {
		bucketTitle = "Support & Triage"
	}
	for _, t := range *activeTasks {
		if strings.EqualFold(strings.TrimSpace(t.Title), bucketTitle) {
			return t.ID, nil
		}
	}
	tid, _, err := s.findOrCreateAutoTask(ctx, store, bucketTitle, "", activeTasks, taskByID)
	if err != nil {
		return "", err
	}
	// 将已解析的排查桶任务 ID 回写配置，避免用户微调标题后重复创建多个排查桶任务。
	at := s.Config().AutoTriage
	at.SupportBucketTaskID = tid
	_, _ = s.UpdateSystemConfig(SystemConfigPatch{AutoTriage: &at})
	return tid, nil
}

func (s *Service) classifyCandidatesWithLLM(
	ctx context.Context,
	store *storage.Store,
	activeTasks []domain.Task,
	threads []domain.AgentThread,
	extRuns []domain.ExternalRun,
	mrs []orphanMRCandidate,
	branches []orphanBranchCandidate,
) ([]llmTriageDecision, error) {
	var sb strings.Builder
	sb.WriteString("## 当前活跃主任务清单\n")
	for _, t := range activeTasks {
		rbs, _ := store.ListRepoBindings(ctx, t.ID)
		branches := make([]string, 0, min(len(rbs), 6))
		for i, rb := range rbs {
			if i >= 6 {
				break
			}
			branches = append(branches, rb.RepoName+":"+rb.BranchName)
		}
		sb.WriteString(fmt.Sprintf("- id=%s | title=%s | product_line=%s | status=%s", t.ID, t.Title, t.ProductLine, t.Status))
		if len(branches) > 0 {
			sb.WriteString(" | branches=" + strings.Join(branches, ", "))
		}
		sb.WriteString("\n")
	}
	sb.WriteString("\n## 待归类的新增/活跃活动\n")

	endDate := time.Now().Format("2006-01-02")
	startDate := time.Now().AddDate(0, 0, -7).Format("2006-01-02")
	for _, th := range threads {
		sn, _, _ := extractThreadPeriodHighlights(ctx, store, th, startDate, endDate, 2, 240, 520)
		if sn == "" {
			sn = truncateRunes(strings.ReplaceAll(th.Summary, "\n", " "), 300)
		}
		sb.WriteString(fmt.Sprintf("- candidate_id=thread:%s | type=agent_thread | source=%s | title=%s | workspace=%s | summary=%s\n",
			th.ID, th.Source, truncateRunes(th.Title, 90), truncateRunes(th.Workspace, 100), sn))
	}
	for _, mr := range mrs {
		sbNote := mr.BranchName
		if !mr.SourceBranchExists && sbNote != "" {
			sbNote += " (已合入删除)"
		}
		sb.WriteString(fmt.Sprintf("- candidate_id=%s | type=merge_request | state=%s | repo=%s | branch=%s | key=%s | title=%s\n",
			mr.ID, mr.State, mr.RepoName, sbNote, mr.MRKey, truncateRunes(mr.Title, 110)))
	}
	for _, br := range branches {
		sb.WriteString(fmt.Sprintf("- candidate_id=%s | type=feature_branch | repo=%s | branch=%s | commit_date=%s | commit_subject=%s\n",
			br.ID, br.RepoName, br.BranchName, truncateRunes(br.CommitDate, 19), truncateRunes(br.CommitSubject, 110)))
	}
	for _, er := range extRuns {
		sb.WriteString(fmt.Sprintf("- candidate_id=extrun:%s | type=external_run | provider=%s | key=%s | status=%s | title=%s | summary=%s\n",
			er.ID, er.Provider, er.ExternalKey, er.RunStatus, truncateRunes(er.Title, 90), truncateRunes(strings.ReplaceAll(er.ResultSummary, "\n", " "), 180)))
	}

	sb.WriteString(`
请为每条待归类活动输出归属决策（严格按单个合法 JSON 对象输出，不要 Markdown 围栏）：
{
  "decisions": [
    {
      "candidate_id": "原样 candidate_id",
      "action": "link_existing | create_deliverable | route_support_bucket | ignore_noise",
      "task_ids": ["仅 action=link_existing 时填写，支持多选（长对话跨多个专题时）"],
      "new_task_title": "仅 action=create_deliverable 时填写，参考现有主任务粒度（版本/项目 + 模块）",
      "new_product_line": "可选，产品或项目前缀",
      "subtask_title": "仅 action=route_support_bucket 时填写具体排查项标题",
      "subtask_status": "in_progress|done|blocked",
      "subtask_detail": "简明结论或当前卡点",
      "reason": "1句依据"
    }
  ]
}
判定准则：
1. 严格区分不同产品线与版本前缀，禁止跨产品线错配（例如产品A的问题绝不可挂到产品B任务下）。
2. 能归入已有主任务时优先 link_existing；单条长对话同时处理多个主任务时，task_ids 可填多个。
3. 无法归入已有主任务时：
   - A类（未合并 MR、活跃特性分支、有明确交付的对话）-> create_deliverable；
   - 已合并的历史 MR（state=merged）若不属于任何当前活跃主任务（例如原任务已归档），必须返回 ignore_noise，严禁为已合并 MR 新建进行中任务；
   - B类（纯排查、故障分析、临时协助，无代码或工单交付）-> route_support_bucket；
   - C类（个人电脑/浏览器/工具账号故障、环境运维杂项、纯闲聊问答）-> ignore_noise。`)

	route := s.Config().AutoTriage.LLMRoute
	if strings.TrimSpace(route) == "" {
		route = "digest"
	}
	llmCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	raw, _, err := s.GenerateWithLLM(llmCtx, route, "", sb.String(), components.GenerateOptions{
		System:      "你是严谨的工程活动归类引擎。只依据客观事实与产品作用域输出严格 JSON，宁可按规则分流也不可跨产品误归属。",
		MaxTokens:   1800,
		Temperature: 0.1,
	})
	if err != nil {
		return nil, err
	}
	var parsed llmTriageResponse
	if err := json.Unmarshal([]byte(extractJSONObject(raw)), &parsed); err != nil {
		return nil, fmt.Errorf("解析归类结果失败: %w", err)
	}
	return parsed.Decisions, nil
}

func nonEmpty(a, b string) string {
	return textutil.NonEmpty(a, b)
}
