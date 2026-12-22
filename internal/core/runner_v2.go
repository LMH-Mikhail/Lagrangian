package core

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/runner"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

type ResumeAutoRunInput struct {
	RunnerID string `json:"runner_id,omitempty"`
	Guidance string `json:"guidance,omitempty"`
}

type AutoRunScheduleInput struct {
	Name           string             `json:"name"`
	CronExpr       string             `json:"cron_expr"`
	TaskID         string             `json:"task_id"`
	TemplateID     string             `json:"template_id"`
	RunnerID       string             `json:"runner_id"`
	ExecutionMode  string             `json:"execution_mode"`
	WorkstationID  string             `json:"workstation_id"`
	DeliveryPolicy string             `json:"delivery_policy"`
	Contract       domain.RunContract `json:"contract"`
	OverlapPolicy  string             `json:"overlap_policy"` // "skip_if_running" | "allow"
	Enabled        *bool              `json:"enabled"`
}

func (s *Service) registerRunSteerChan(runID string) chan domain.AutoRunSteer {
	ch := make(chan domain.AutoRunSteer, 8)
	s.mu.Lock()
	if s.runSteerChans == nil {
		s.runSteerChans = map[string]chan domain.AutoRunSteer{}
	}
	s.runSteerChans[runID] = ch
	s.mu.Unlock()
	return ch
}

func (s *Service) unregisterRunSteerChan(runID string) {
	s.mu.Lock()
	delete(s.runSteerChans, runID)
	s.mu.Unlock()
}

func (s *Service) notifyRunSteer(runID string, st domain.AutoRunSteer) bool {
	s.mu.RLock()
	ch := s.runSteerChans[runID]
	s.mu.RUnlock()
	if ch == nil {
		return false
	}
	select {
	case ch <- st:
		return true
	default:
		return false
	}
}

// ListAutoRunEvents returns structured execution timeline events for a run.
func (s *Service) ListAutoRunEvents(ctx context.Context, runID string, limit int) ([]domain.AutoRunEvent, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListAutoRunEvents(ctx, strings.TrimSpace(runID), limit)
}

// SteerAutoRun sends a live follow-up / course-correction instruction to a run.
//   - If running: persists steer and immediately signals the active turn to
//     gracefully interrupt and resume on the same session & worktree.
//   - If waiting_input: answers the open pending decision with the message.
//   - If failed/canceled: resumes the run from its checkpoint with the message.
func (s *Service) SteerAutoRun(ctx context.Context, runID, message string) (domain.AutoRunSteer, domain.AutoRunDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoRunSteer{}, domain.AutoRunDetail{}, err
	}
	runID = strings.TrimSpace(runID)
	msg := strings.TrimSpace(message)
	if runID == "" || msg == "" {
		return domain.AutoRunSteer{}, domain.AutoRunDetail{}, fmt.Errorf("%w: 任务 ID 与插话内容不能为空", ErrValidation)
	}
	detail, err := store.GetAutoRunDetail(ctx, runID)
	if err != nil {
		return domain.AutoRunSteer{}, domain.AutoRunDetail{}, err
	}

	// If waiting_input with open decision, route directly to decision answer
	if detail.Run.Status == "waiting_input" {
		for _, d := range detail.Decisions {
			if d.Status == "deferred" || d.Status == "notified" {
				_, updatedDet, aerr := s.AnswerAutoRunDecision(ctx, d.ID, msg, "web-steer", false)
				if aerr != nil {
					return domain.AutoRunSteer{}, domain.AutoRunDetail{}, aerr
				}
				st, _ := store.CreateAutoRunSteer(ctx, runID, msg)
				_ = store.MarkAutoRunSteerApplied(ctx, st.ID)
				_, _ = store.AppendAutoRunEvent(ctx, domain.AutoRunEvent{
					RunID: runID,
					Stage: detail.Run.CurrentStage,
					Kind:  "steer",
					Title: "用户回复挂起决策并恢复执行",
					Body:  msg,
				})
				return st, updatedDet, nil
			}
		}
	}

	// If failed or canceled, resume from checkpoint carrying this guidance
	if detail.Run.Status == "failed" || detail.Run.Status == "canceled" {
		resumedDet, rerr := s.ResumeAutoRun(ctx, runID, ResumeAutoRunInput{Guidance: msg})
		if rerr != nil {
			return domain.AutoRunSteer{}, domain.AutoRunDetail{}, rerr
		}
		steers, _ := store.ListAutoRunSteers(ctx, runID, "", 10)
		var last domain.AutoRunSteer
		if len(steers) > 0 {
			last = steers[len(steers)-1]
		}
		return last, resumedDet, nil
	}

	st, err := store.CreateAutoRunSteer(ctx, runID, msg)
	if err != nil {
		return domain.AutoRunSteer{}, domain.AutoRunDetail{}, err
	}
	_, _ = store.AppendAutoRunEvent(ctx, domain.AutoRunEvent{
		RunID: runID,
		Stage: detail.Run.CurrentStage,
		Kind:  "steer",
		Title: "收到运行中插话指令",
		Body:  msg,
	})
	_ = s.notifyRunSteer(runID, st)
	refreshed, _ := store.GetAutoRunDetail(ctx, runID)
	return st, refreshed, nil
}

// ResumeAutoRun resumes a failed or canceled AutoRun from its last incomplete
// stage while preserving its existing git worktree, branch, and passed stages.
// Optionally switches to a different runner and/or injects user guidance.
func (s *Service) ResumeAutoRun(ctx context.Context, runID string, in ResumeAutoRunInput) (domain.AutoRunDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	runID = strings.TrimSpace(runID)
	detail, err := store.GetAutoRunDetail(ctx, runID)
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	if detail.Run.Status != "failed" && detail.Run.Status != "canceled" {
		return domain.AutoRunDetail{}, fmt.Errorf("%w: 当前状态为 %s，仅已失败或已取消的任务支持断点续跑", ErrValidation, detail.Run.Status)
	}

	newRunnerID := strings.TrimSpace(in.RunnerID)
	switchedRunner := false
	if newRunnerID != "" && newRunnerID != detail.Run.RunnerID {
		ag, rerr := store.GetAgentRunner(ctx, newRunnerID)
		if rerr != nil {
			return domain.AutoRunDetail{}, fmt.Errorf("%w: 指定的执行器不存在", ErrValidation)
		}
		if !ag.Enabled {
			return domain.AutoRunDetail{}, fmt.Errorf("%w: 执行器 %s 当前未启用", ErrValidation, ag.Name)
		}
		switchedRunner = true
	}

	guidance := strings.TrimSpace(in.Guidance)
	if guidance != "" {
		_, _ = store.CreateAutoRunSteer(ctx, runID, guidance)
	}

	updated, err := store.UpdateAutoRun(ctx, runID, func(r *domain.AutoRun) error {
		r.Status = "queued"
		r.ErrorMsg = ""
		r.FailureCategory = ""
		r.FinishedAt = nil
		r.ClaimedBy = ""
		if switchedRunner {
			r.RunnerID = newRunnerID
			r.ActiveRunnerID = newRunnerID
			r.CLISessionID = "" // different CLI runner cannot share native session ID
		}
		if r.MaxAttempts <= r.AttemptCount {
			r.MaxAttempts = r.AttemptCount + 1
		}
		return nil
	})
	if err != nil {
		return domain.AutoRunDetail{}, err
	}

	evTitle := "手动触发断点续跑"
	evBody := "保留已有工作区与已完成步骤，从中断步骤继续执行"
	if switchedRunner {
		evTitle = "切换执行器并断点续跑"
		evBody = fmt.Sprintf("切换执行器为 %s；%s", newRunnerID, evBody)
	}
	if guidance != "" {
		evBody += "\n补充指令：" + guidance
	}
	_, _ = store.AppendAutoRunEvent(ctx, domain.AutoRunEvent{
		RunID: runID,
		Stage: detail.Run.CurrentStage,
		Kind:  "retry",
		Title: evTitle,
		Body:  evBody,
	})

	if updated.ExecutionMode == "local_runner" {
		s.tryDispatchResumedLocalRun(context.Background(), time.Now(), updated.ID)
	}
	return store.GetAutoRunDetail(ctx, runID)
}

// buildRunnerCandidateChain resolves [primary, ...enabled unique fallbacks]
// for local failover when quota/auth failures occur.
func (s *Service) buildRunnerCandidateChain(ctx context.Context, store *storage.Store, primary domain.AgentRunner) []domain.AgentRunner {
	chain := []domain.AgentRunner{primary}
	seen := map[string]bool{primary.ID: true}
	for _, fid := range primary.FallbackRunnerIDs {
		fid = strings.TrimSpace(fid)
		if fid == "" || seen[fid] {
			continue
		}
		seen[fid] = true
		fb, err := store.GetAgentRunner(ctx, fid)
		if err != nil || !fb.Enabled || fb.ExecutionMode != primary.ExecutionMode {
			continue
		}
		chain = append(chain, fb)
	}
	return chain
}

// loadRunResumeCheckpoint inspects both answered decisions and existing stage
// records so both waiting_input resumes AND failed-step retries/resumes skip
// already-passed steps cleanly and carry forward prior progress summaries.
func (s *Service) loadRunResumeCheckpoint(ctx context.Context, store *storage.Store, runID string) (int, string, []domain.AutoRunDecision) {
	resumeSeq, resumeTranscript, resolvedDecisions := s.loadRunResumeState(ctx, runID)

	detail, err := store.GetAutoRunDetail(ctx, runID)
	if err == nil && len(detail.Stages) > 0 && resumeSeq == 0 {
		firstIncomplete := -1
		var passedLines []string
		for i, st := range detail.Stages {
			if st.Status == "passed" || st.Status == "skipped" {
				summary := strings.TrimSpace(st.Summary)
				if summary == "" {
					summary = "已完成"
				}
				passedLines = append(passedLines, fmt.Sprintf("- 步骤 %d「%s」：%s", st.Seq, st.Stage, summary))
			} else if firstIncomplete < 0 {
				firstIncomplete = i
			}
		}
		if firstIncomplete > 0 {
			resumeSeq = firstIncomplete
			if resumeTranscript == "" && len(passedLines) > 0 {
				resumeTranscript = "前序已完成步骤摘要（工作区改动均已保留，请从当前步骤继续）：\n" + strings.Join(passedLines, "\n")
			}
		}
	}

	// Drain any pending steer messages and fold them into resume transcript
	if steers, serr := store.ListAutoRunSteers(ctx, runID, "pending", 20); serr == nil && len(steers) > 0 {
		var steerLines []string
		for _, st := range steers {
			steerLines = append(steerLines, "- "+strings.TrimSpace(st.Message))
			_ = store.MarkAutoRunSteerApplied(ctx, st.ID)
		}
		block := "[用户最新实时插话/纠偏指令（最高优先级，请立即按此调整后续执行）]\n" + strings.Join(steerLines, "\n")
		if strings.TrimSpace(resumeTranscript) != "" {
			resumeTranscript = strings.TrimSpace(resumeTranscript) + "\n\n" + block
		} else {
			resumeTranscript = block
		}
	}

	return resumeSeq, resumeTranscript, resolvedDecisions
}

// RecoverInterruptedAutoRuns scans local_runner runs left in running/claimed
// state on server startup (whose child process died with the previous server)
// and safely re-queues them for checkpoint resume or marks them recoverable.
func (s *Service) RecoverInterruptedAutoRuns(ctx context.Context) int {
	store, _, err := s.requireStore()
	if err != nil {
		return 0
	}
	orphans, err := store.ListActiveLocalAutoRuns(ctx)
	if err != nil || len(orphans) == 0 {
		return 0
	}
	recovered := 0
	now := time.Now().UTC()
	for _, r := range orphans {
		_ = s.ReleaseEnvLocksByRun(ctx, r.ID)
		maxAtt := r.MaxAttempts
		if maxAtt <= 0 {
			maxAtt = 2
		}
		if r.AttemptCount < maxAtt {
			_, _ = store.UpdateAutoRun(ctx, r.ID, func(cur *domain.AutoRun) error {
				cur.Status = "queued"
				cur.ClaimedBy = ""
				cur.FailureCategory = runner.FailureInterrupted
				cur.ErrorMsg = ""
				return nil
			})
			_, _ = store.AppendAutoRunEvent(ctx, domain.AutoRunEvent{
				RunID: r.ID,
				Stage: r.CurrentStage,
				Kind:  "system",
				Title: "服务端重启自恢复",
				Body:  "检测到服务端重启导致执行中断，已保留工作区并自动重新入队从中断步骤续跑。",
			})
			recovered++
		} else {
			_, _ = store.UpdateAutoRun(ctx, r.ID, func(cur *domain.AutoRun) error {
				cur.Status = "failed"
				cur.ClaimedBy = ""
				cur.FailureCategory = runner.FailureInterrupted
				cur.ErrorMsg = "服务端重启中断，自动重试次数已耗尽；工作区现场已保留，可一键手动续跑"
				cur.FinishedAt = &now
				return nil
			})
			_, _ = store.AppendAutoRunEvent(ctx, domain.AutoRunEvent{
				RunID: r.ID,
				Stage: r.CurrentStage,
				Kind:  "error",
				Title: "服务端重启中断（待手动续跑）",
				Body:  "自动重试次数已达上限，工作区现场已保留，可点击「断点续跑」恢复。",
			})
			recovered++
		}
	}
	if recovered > 0 {
		log.Printf("[auto_runner] startup recovered %d interrupted local run(s)", recovered)
	}
	return recovered
}

// handleDependentRunsOnFinish updates any queued runs that depend on finishedRun.
func (s *Service) handleDependentRunsOnFinish(ctx context.Context, store *storage.Store, finishedRun domain.AutoRun) {
	if strings.TrimSpace(finishedRun.ScheduleID) != "" {
		_, _ = store.UpdateAutoRunSchedule(ctx, finishedRun.ScheduleID, func(sc *domain.AutoRunSchedule) error {
			if sc.LastRunID == finishedRun.ID || sc.LastRunID == "" {
				sc.LastRunID = finishedRun.ID
				sc.LastRunStatus = finishedRun.Status
			}
			return nil
		})
	}

	deps, err := store.ListDependentQueuedAutoRuns(ctx, finishedRun.ID)
	if err != nil || len(deps) == 0 {
		return
	}
	now := time.Now().UTC()
	for _, dep := range deps {
		trig := strings.ToLower(strings.TrimSpace(dep.TriggerOn))
		if trig == "" {
			trig = "succeeded"
		}
		satisfied := false
		if trig == "completed" {
			satisfied = finishedRun.Status != "canceled"
		} else {
			satisfied = finishedRun.Status == "succeeded" || finishedRun.Status == "needs_review"
		}
		if satisfied {
			_, _ = store.AppendAutoRunEvent(ctx, domain.AutoRunEvent{
				RunID: dep.ID,
				Kind:  "system",
				Title: "前置依赖已满足",
				Body:  fmt.Sprintf("前置任务 %s 已结束（%s），当前任务解除等待进入调度。", finishedRun.ID, finishedRun.Status),
			})
			continue
		}
		_, _ = store.UpdateAutoRun(ctx, dep.ID, func(cur *domain.AutoRun) error {
			cur.Status = "canceled"
			cur.ErrorMsg = fmt.Sprintf("前置依赖任务 %s 状态为 %s，未满足触发条件（%s），已自动取消", finishedRun.ID, finishedRun.Status, trig)
			cur.FinishedAt = &now
			return nil
		})
		_, _ = store.AppendAutoRunEvent(ctx, domain.AutoRunEvent{
			RunID: dep.ID,
			Kind:  "system",
			Title: "前置依赖未满足，已自动取消",
			Body:  fmt.Sprintf("前置任务 %s 状态为 %s，未满足条件 %s。", finishedRun.ID, finishedRun.Status, trig),
		})
	}
}

func isParentDependencySatisfied(ctx context.Context, store *storage.Store, r domain.AutoRun) bool {
	depID := strings.TrimSpace(r.DependsOnRunID)
	if depID == "" || store == nil {
		return true
	}
	parent, err := store.GetAutoRunDetail(ctx, depID)
	if err != nil {
		return false
	}
	trig := strings.ToLower(strings.TrimSpace(r.TriggerOn))
	if trig == "" {
		trig = "succeeded"
	}
	switch parent.Run.Status {
	case "succeeded", "needs_review":
		return true
	case "failed":
		return trig == "completed"
	default:
		return false
	}
}

// --- Recurring Cron Schedules (Autopilot) ---

func (s *Service) ListAutoRunSchedules(ctx context.Context) ([]domain.AutoRunSchedule, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListAutoRunSchedules(ctx)
}

func (s *Service) CreateAutoRunSchedule(ctx context.Context, in AutoRunScheduleInput) (domain.AutoRunSchedule, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoRunSchedule{}, err
	}
	name := strings.TrimSpace(in.Name)
	cronExpr := strings.TrimSpace(in.CronExpr)
	if name == "" || cronExpr == "" {
		return domain.AutoRunSchedule{}, fmt.Errorf("%w: 定时编排名称与 Cron 表达式不能为空", ErrValidation)
	}
	if len(strings.Fields(cronExpr)) != 5 {
		return domain.AutoRunSchedule{}, fmt.Errorf("%w: Cron 表达式需为标准 5 位格式（分 时 日 月 周），例如 0 2 * * *", ErrValidation)
	}
	if strings.TrimSpace(in.TaskID) == "" {
		return domain.AutoRunSchedule{}, fmt.Errorf("%w: 必须关联一个任务", ErrValidation)
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	overlap := strings.TrimSpace(in.OverlapPolicy)
	if overlap != "allow" {
		overlap = "skip_if_running"
	}
	return store.CreateAutoRunSchedule(ctx, domain.AutoRunSchedule{
		Name:           name,
		CronExpr:       cronExpr,
		TaskID:         strings.TrimSpace(in.TaskID),
		TemplateID:     strings.TrimSpace(in.TemplateID),
		RunnerID:       strings.TrimSpace(in.RunnerID),
		ExecutionMode:  normalizeExecutionMode(in.ExecutionMode),
		WorkstationID:  strings.TrimSpace(in.WorkstationID),
		DeliveryPolicy: strings.TrimSpace(in.DeliveryPolicy),
		Contract:       in.Contract,
		OverlapPolicy:  overlap,
		Enabled:        enabled,
	})
}

func (s *Service) UpdateAutoRunSchedule(ctx context.Context, id string, in AutoRunScheduleInput) (domain.AutoRunSchedule, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoRunSchedule{}, err
	}
	return store.UpdateAutoRunSchedule(ctx, strings.TrimSpace(id), func(sc *domain.AutoRunSchedule) error {
		if n := strings.TrimSpace(in.Name); n != "" {
			sc.Name = n
		}
		if expr := strings.TrimSpace(in.CronExpr); expr != "" {
			if len(strings.Fields(expr)) != 5 {
				return fmt.Errorf("%w: Cron 表达式需为标准 5 位格式", ErrValidation)
			}
			sc.CronExpr = expr
		}
		if tid := strings.TrimSpace(in.TaskID); tid != "" {
			sc.TaskID = tid
		}
		if tpl := strings.TrimSpace(in.TemplateID); tpl != "" {
			sc.TemplateID = tpl
		}
		if rid := strings.TrimSpace(in.RunnerID); rid != "" {
			sc.RunnerID = rid
		}
		if em := strings.TrimSpace(in.ExecutionMode); em != "" {
			sc.ExecutionMode = normalizeExecutionMode(em)
		}
		if in.WorkstationID != "" || sc.ExecutionMode == "local_runner" {
			sc.WorkstationID = strings.TrimSpace(in.WorkstationID)
		}
		if dp := strings.TrimSpace(in.DeliveryPolicy); dp != "" {
			sc.DeliveryPolicy = dp
		}
		if strings.TrimSpace(in.Contract.Goal) != "" || len(in.Contract.Steps) > 0 || len(in.Contract.Repos) > 0 {
			sc.Contract = in.Contract
		}
		if op := strings.TrimSpace(in.OverlapPolicy); op != "" {
			if op != "allow" {
				op = "skip_if_running"
			}
			sc.OverlapPolicy = op
		}
		if in.Enabled != nil {
			sc.Enabled = *in.Enabled
		}
		return nil
	})
}

func (s *Service) DeleteAutoRunSchedule(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteAutoRunSchedule(ctx, strings.TrimSpace(id))
}

func (s *Service) TriggerAutoRunSchedule(ctx context.Context, scheduleID, triggerSource string) (domain.AutoRunDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	sc, err := store.GetAutoRunSchedule(ctx, strings.TrimSpace(scheduleID))
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	if triggerSource == "cron" && sc.OverlapPolicy != "allow" {
		if active, aerr := store.HasActiveRunForSchedule(ctx, sc.ID); aerr == nil && active {
			return domain.AutoRunDetail{}, fmt.Errorf("%w: 定时编排 %s 仍有运行中或排队中的实例，已跳过本次触发", ErrValidation, sc.Name)
		}
	}
	contract := sc.Contract
	if strings.TrimSpace(contract.Goal) == "" {
		contract.Goal = fmt.Sprintf("[定时] %s", sc.Name)
	}
	detail, err := s.EnqueueAutoRun(ctx, EnqueueAutoRunInput{
		TaskID:         sc.TaskID,
		TemplateID:     sc.TemplateID,
		RunnerID:       sc.RunnerID,
		ExecutionMode:  sc.ExecutionMode,
		WorkstationID:  sc.WorkstationID,
		ScheduleMode:   "immediate",
		DeliveryPolicy: sc.DeliveryPolicy,
		Goal:           contract.Goal,
		Contract:       contract,
		ScheduleID:     sc.ID,
	})
	if err != nil {
		return domain.AutoRunDetail{}, err
	}
	now := time.Now().UTC()
	_, _ = store.UpdateAutoRunSchedule(ctx, sc.ID, func(cur *domain.AutoRunSchedule) error {
		cur.LastRunID = detail.Run.ID
		cur.LastRunStatus = detail.Run.Status
		cur.LastTriggeredAt = &now
		return nil
	})
	_, _ = store.AppendAutoRunEvent(ctx, domain.AutoRunEvent{
		RunID: detail.Run.ID,
		Kind:  "system",
		Title: "由定时编排触发",
		Body:  fmt.Sprintf("定时编排「%s」（%s · 来源：%s）自动创建执行实例。", sc.Name, sc.CronExpr, triggerSource),
	})
	if s.schedulerCtx != nil {
		go s.dispatchLocalAutoRuns(s.schedulerCtx, time.Now())
	}
	return detail, nil
}

func (s *Service) EvaluateAutoRunSchedules(ctx context.Context, now time.Time, slotKey string) {
	store, cfg, err := s.requireStore()
	if err != nil || !cfg.Components.Runner.Enabled {
		return
	}
	schedules, err := store.ListAutoRunSchedules(ctx)
	if err != nil {
		return
	}
	for _, sc := range schedules {
		if !sc.Enabled || strings.TrimSpace(sc.CronExpr) == "" {
			continue
		}
		if !MatchCronExpr(sc.CronExpr, now) {
			continue
		}
		dedupeKey := "cron-autorun:" + sc.ID + ":" + slotKey
		s.mu.Lock()
		if s.cronExecuted == nil {
			s.cronExecuted = map[string]bool{}
		}
		already := s.cronExecuted[dedupeKey]
		s.cronExecuted[dedupeKey] = true
		s.mu.Unlock()
		if already {
			continue
		}
		if _, err := s.TriggerAutoRunSchedule(ctx, sc.ID, "cron"); err != nil {
			log.Printf("[cron/autorun] schedule %s skipped/failed: %v", sc.Name, err)
		}
	}
}
