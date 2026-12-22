// 文件职责：管理工作报告异步生成任务（ReportGenerationJob）的进程内生命周期、分阶段进度与取消控制。
// 关键不变量：所有状态读写受 reportJobsMu 互斥锁保护，对外始终返回深拷贝快照；
// 已终态/已取消的任务不会被后续延迟回调回写覆盖，且仅保留最近有限条历史任务防止内存泄漏。

package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// maxRetainedFinishedReportJobs 限制内存中保留的已结束报告任务数量，避免长周期运行导致内存无界增长。
const maxRetainedFinishedReportJobs = 20

// reportJobEntry 保存单次报告生成任务的实时快照、各阶段起始时间及用于中途终止的 cancel 句柄。
type reportJobEntry struct {
	job       domain.ReportGenerationJob
	stepStart map[string]time.Time
	cancel    context.CancelFunc
}

func defaultReportGenerationSteps() []domain.ReportGenerationStep {
	return []domain.ReportGenerationStep{
		{Key: "prepare", Label: "解析周期与模板", Status: "pending"},
		{Key: "collect", Label: "采集工程证据", Status: "pending"},
		{Key: "synthesize", Label: "AI 模型合成", Status: "pending"},
		{Key: "verify", Label: "事实核验", Status: "pending"},
		{Key: "save", Label: "保存快照与推送", Status: "pending"},
	}
}

// cloneReportJob 返回任务快照的深拷贝，避免调用方并发读取切片或指针字段时触发数据竞争。
func cloneReportJob(j domain.ReportGenerationJob) domain.ReportGenerationJob {
	out := j
	if len(j.Steps) > 0 {
		out.Steps = append([]domain.ReportGenerationStep(nil), j.Steps...)
	}
	if len(j.Logs) > 0 {
		out.Logs = append([]string(nil), j.Logs...)
	}
	if j.Evidence != nil {
		ev := *j.Evidence
		out.Evidence = &ev
	}
	if j.FinishedAt != nil {
		t := *j.FinishedAt
		out.FinishedAt = &t
	}
	return out
}

func (s *Service) registerReportJob(title, configID, trigger, periodStart, periodEnd string, cancel context.CancelFunc) domain.ReportGenerationJob {
	now := time.Now().UTC()
	trig := strings.TrimSpace(trigger)
	if trig == "" {
		trig = "manual"
	}
	if strings.TrimSpace(title) == "" {
		title = "工程工作报告"
	}
	job := domain.ReportGenerationJob{
		ID:           "rjob-" + uuid.NewString()[:8],
		ConfigID:     strings.TrimSpace(configID),
		Title:        strings.TrimSpace(title),
		Trigger:      trig,
		PeriodStart:  strings.TrimSpace(periodStart),
		PeriodEnd:    strings.TrimSpace(periodEnd),
		Status:       "running",
		CurrentStage: "prepare",
		ProgressPct:  5,
		Steps:        defaultReportGenerationSteps(),
		StartedAt:    now,
		UpdatedAt:    now,
	}

	s.reportJobsMu.Lock()
	defer s.reportJobsMu.Unlock()
	if s.reportJobs == nil {
		s.reportJobs = map[string]*reportJobEntry{}
	}
	s.reportJobs[job.ID] = &reportJobEntry{
		job:       job,
		stepStart: map[string]time.Time{},
		cancel:    cancel,
	}
	s.reportJobOrder = append([]string{job.ID}, s.reportJobOrder...)
	s.pruneReportJobsLocked()
	return cloneReportJob(job)
}

// pruneReportJobsLocked 在持有 reportJobsMu 时裁剪过期的已结束任务；
// 运行中（running）任务始终保留，不会被淘汰。
func (s *Service) pruneReportJobsLocked() {
	finished := 0
	kept := make([]string, 0, len(s.reportJobOrder))
	for _, id := range s.reportJobOrder {
		e, ok := s.reportJobs[id]
		if !ok {
			continue
		}
		if e.job.Status == "running" {
			kept = append(kept, id)
			continue
		}
		finished++
		if finished <= maxRetainedFinishedReportJobs {
			kept = append(kept, id)
		} else {
			delete(s.reportJobs, id)
		}
	}
	s.reportJobOrder = kept
}

func (s *Service) mutateReportJob(jobID string, fn func(e *reportJobEntry)) {
	if strings.TrimSpace(jobID) == "" {
		return
	}
	s.reportJobsMu.Lock()
	defer s.reportJobsMu.Unlock()
	e, ok := s.reportJobs[jobID]
	if !ok {
		return
	}
	fn(e)
	e.job.UpdatedAt = time.Now().UTC()
}

func (s *Service) startReportJobStep(jobID, stepKey string, pct int, detail string) {
	now := time.Now().UTC()
	s.mutateReportJob(jobID, func(e *reportJobEntry) {
		if e.job.Status != "running" {
			return
		}
		e.job.CurrentStage = stepKey
		if pct > e.job.ProgressPct {
			e.job.ProgressPct = pct
		}
		e.stepStart[stepKey] = now
		for i := range e.job.Steps {
			if e.job.Steps[i].Key == stepKey {
				e.job.Steps[i].Status = "running"
				if detail != "" {
					e.job.Steps[i].Detail = detail
				}
				e.job.Steps[i].StartedAt = now.Format(time.RFC3339)
				break
			}
		}
	})
}

func (s *Service) updateReportJobStepDetail(jobID, stepKey string, pct int, detail string) {
	s.mutateReportJob(jobID, func(e *reportJobEntry) {
		if e.job.Status != "running" {
			return
		}
		if pct > e.job.ProgressPct {
			e.job.ProgressPct = pct
		}
		for i := range e.job.Steps {
			if e.job.Steps[i].Key == stepKey {
				if detail != "" {
					e.job.Steps[i].Detail = detail
				}
				break
			}
		}
	})
}

func (s *Service) finishReportJobStep(jobID, stepKey, status string, pct int, detail string) {
	now := time.Now().UTC()
	s.mutateReportJob(jobID, func(e *reportJobEntry) {
		if e.job.Status != "running" && status != "canceled" && status != "failed" {
			return
		}
		if pct > e.job.ProgressPct {
			e.job.ProgressPct = pct
		}
		for i := range e.job.Steps {
			if e.job.Steps[i].Key == stepKey {
				e.job.Steps[i].Status = status
				if detail != "" {
					e.job.Steps[i].Detail = detail
				}
				e.job.Steps[i].FinishedAt = now.Format(time.RFC3339)
				if st, ok := e.stepStart[stepKey]; ok {
					e.job.Steps[i].DurationMS = now.Sub(st).Milliseconds()
				}
				break
			}
		}
	})
}

func (s *Service) appendReportJobLog(jobID, line string) {
	msg := strings.TrimSpace(line)
	if msg == "" {
		return
	}
	stamped := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)
	s.mutateReportJob(jobID, func(e *reportJobEntry) {
		e.job.Logs = append(e.job.Logs, stamped)
		if len(e.job.Logs) > 40 {
			e.job.Logs = e.job.Logs[len(e.job.Logs)-40:]
		}
	})
}

// finalizeReportJob 将任务收敛至终态并补齐尚未结束的步骤状态。
// 若任务已先被手动取消，则忽略后续异步完成回写，防止竞态覆盖 canceled 状态。
func (s *Service) finalizeReportJob(jobID, status, snapshotID, llmModel, errMsg string) {
	now := time.Now().UTC()
	s.mutateReportJob(jobID, func(e *reportJobEntry) {
		if e.job.Status == "canceled" && status != "canceled" {
			return
		}
		e.job.Status = status
		if snapshotID != "" {
			e.job.SnapshotID = snapshotID
		}
		if llmModel != "" {
			e.job.LLMModel = llmModel
		}
		if errMsg != "" {
			e.job.Error = errMsg
		}
		if status == "completed" || status == "fallback" {
			e.job.ProgressPct = 100
		}
		for i := range e.job.Steps {
			if e.job.Steps[i].Status == "running" {
				if status == "canceled" {
					e.job.Steps[i].Status = "canceled"
				} else if status == "failed" {
					e.job.Steps[i].Status = "failed"
				} else {
					e.job.Steps[i].Status = "done"
				}
				e.job.Steps[i].FinishedAt = now.Format(time.RFC3339)
				if st, ok := e.stepStart[e.job.Steps[i].Key]; ok {
					e.job.Steps[i].DurationMS = now.Sub(st).Milliseconds()
				}
			}
		}
		e.job.FinishedAt = &now
		e.cancel = nil
		s.pruneReportJobsLocked()
	})
}

// StartReportGenerationJob 在后台异步启动报告生成流水线，使前端刷新页面后仍可持续观测
// 分阶段进度并随时取消；后台上下文绑定至 schedulerCtx（而非 HTTP 请求 ctx），避免请求断开误杀任务。
func (s *Service) StartReportGenerationJob(ctx context.Context, in GenerateReportInput) (domain.ReportGenerationJob, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ReportGenerationJob{}, err
	}
	title := strings.TrimSpace(in.Title)
	periodStart := strings.TrimSpace(in.PeriodStart)
	periodEnd := strings.TrimSpace(in.PeriodEnd)
	if cid := strings.TrimSpace(in.ConfigID); cid != "" {
		cfg, err := store.GetReportConfig(ctx, cid)
		if err != nil {
			return domain.ReportGenerationJob{}, err
		}
		periodType := cfg.PeriodType
		if periodType == "" {
			periodType = "daily"
		}
		periodStart, periodEnd = resolveReportPeriodWithRule(periodType, cfg.PeriodRule, periodStart, periodEnd)
		if title == "" && cfg.Name != "" {
			title = fmt.Sprintf("%s（%s ~ %s）", cfg.Name, periodStart, periodEnd)
		}
	} else {
		periodStart, periodEnd = resolveReportPeriodWithRule("daily", nil, periodStart, periodEnd)
	}
	if title == "" {
		title = fmt.Sprintf("工程工作报告（%s ~ %s）", periodStart, periodEnd)
	}

	s.mu.RLock()
	baseCtx := s.schedulerCtx
	s.mu.RUnlock()
	if baseCtx == nil || baseCtx.Err() != nil {
		baseCtx = context.Background()
	}
	jobCtx, cancel := context.WithCancel(baseCtx)
	job := s.registerReportJob(title, in.ConfigID, in.Trigger, periodStart, periodEnd, cancel)

	go func() {
		defer cancel()
		_, _ = s.generateReportTracked(jobCtx, in, job.ID)
	}()

	return job, nil
}

// ListReportJobs 按最近创建倒序返回进程内缓存的报告生成任务快照。
func (s *Service) ListReportJobs(limit int) []domain.ReportGenerationJob {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	s.reportJobsMu.RLock()
	defer s.reportJobsMu.RUnlock()
	out := make([]domain.ReportGenerationJob, 0, len(s.reportJobOrder))
	for _, id := range s.reportJobOrder {
		if e, ok := s.reportJobs[id]; ok {
			out = append(out, cloneReportJob(e.job))
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

// GetReportJob 返回指定报告生成任务的实时快照副本；不存在时返回 storage.ErrNotFound。
func (s *Service) GetReportJob(id string) (domain.ReportGenerationJob, error) {
	s.reportJobsMu.RLock()
	defer s.reportJobsMu.RUnlock()
	e, ok := s.reportJobs[strings.TrimSpace(id)]
	if !ok {
		return domain.ReportGenerationJob{}, storage.ErrNotFound
	}
	return cloneReportJob(e.job), nil
}

// CancelReportJob 取消正在运行中的报告生成任务并立即将其收敛为 canceled 终态；
// 对已处于终态的任务保持幂等，直接返回当前快照。
func (s *Service) CancelReportJob(id string) (domain.ReportGenerationJob, error) {
	var cancelFn context.CancelFunc
	var found bool
	var alreadyTerminal bool

	s.reportJobsMu.Lock()
	e, ok := s.reportJobs[strings.TrimSpace(id)]
	if ok {
		found = true
		if e.job.Status != "running" {
			alreadyTerminal = true
		} else {
			cancelFn = e.cancel
			e.cancel = nil
		}
	}
	s.reportJobsMu.Unlock()

	if !found {
		return domain.ReportGenerationJob{}, storage.ErrNotFound
	}
	if alreadyTerminal {
		return s.GetReportJob(id)
	}
	if cancelFn != nil {
		cancelFn()
	}
	s.appendReportJobLog(id, "已收到取消指令，终止报告生成")
	s.finalizeReportJob(id, "canceled", "", "", "已手动取消")
	return s.GetReportJob(id)
}

func isReportJobCanceled(ctx context.Context, err error) bool {
	return errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled)
}
