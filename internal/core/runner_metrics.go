// 文件职责：聚合自主执行引擎（AutoRunner）在指定时间窗口内的成功率、耗时、重试与失败归因指标。
// 关键不变量：仅统计有效终态（succeeded/needs_review/failed）作为成功率分母，自动排除取消与异常超长耗时样本。

package core

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/runner"
)

// RunnerFailureBucket 表示按失败归因类别汇总的计数桶。
type RunnerFailureBucket struct {
	Category string `json:"category"`
	Label    string `json:"label"`
	Count    int    `json:"count"`
}

// RunnerStageMetrics 表示单个流水线阶段的执行次数、成败分布与平均耗时。
type RunnerStageMetrics struct {
	Stage          string `json:"stage"`
	Total          int    `json:"total"`
	Passed         int    `json:"passed"`
	Failed         int    `json:"failed"`
	AvgDurationSec int    `json:"avg_duration_sec"`
}

// RunnerTemplateMetrics 表示按工作流模板维度聚合的可靠性与失败分布指标。
type RunnerTemplateMetrics struct {
	TemplateID         string                `json:"template_id"`
	TotalRuns          int                   `json:"total_runs"`
	CompletedRuns      int                   `json:"completed_runs"`
	Succeeded          int                   `json:"succeeded"`
	NeedsReview        int                   `json:"needs_review"`
	Failed             int                   `json:"failed"`
	Canceled           int                   `json:"canceled"`
	Active             int                   `json:"active"`
	SuccessRate        float64               `json:"success_rate"`
	AvgDurationSec     int                   `json:"avg_duration_sec"`
	RetriedRuns        int                   `json:"retried_runs"`
	TopFailureCategory string                `json:"top_failure_category,omitempty"`
	TopFailureLabel    string                `json:"top_failure_label,omitempty"`
	FailureBreakdown   []RunnerFailureBucket `json:"failure_breakdown"`
}

// RunnerMetricsSummary 为自主执行引擎的全局可观测性汇总视图，包含模板维度与热点瓶颈阶段（Top 6）。
type RunnerMetricsSummary struct {
	WindowDays       int                     `json:"window_days"`
	TotalRuns        int                     `json:"total_runs"`
	CompletedRuns    int                     `json:"completed_runs"`
	Succeeded        int                     `json:"succeeded"`
	NeedsReview      int                     `json:"needs_review"`
	Failed           int                     `json:"failed"`
	Canceled         int                     `json:"canceled"`
	Active           int                     `json:"active"`
	SuccessRate      float64                 `json:"success_rate"`
	AvgDurationSec   int                     `json:"avg_duration_sec"`
	RetriedRuns      int                     `json:"retried_runs"`
	FailureBreakdown []RunnerFailureBucket   `json:"failure_breakdown"`
	Templates        []RunnerTemplateMetrics `json:"templates"`
	HotspotStages    []RunnerStageMetrics    `json:"hotspot_stages"`
}

// GetRunnerMetrics 计算指定天数窗口内的模板级与阶段级可靠性、耗时、重试率及失败归因分布。
// windowDays <= 0 时聚合全量历史记录，上限截断至 365 天；耗时统计自动剔除超过 7 天的异常离群样本。
func (s *Service) GetRunnerMetrics(ctx context.Context, windowDays int) (RunnerMetricsSummary, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return RunnerMetricsSummary{}, err
	}
	if windowDays < 0 {
		windowDays = 0
	}
	if windowDays > 365 {
		windowDays = 365
	}
	var since *time.Time
	if windowDays > 0 {
		t := time.Now().UTC().AddDate(0, 0, -windowDays)
		since = &t
	}

	runRows, err := store.ListAutoRunMetricsRows(ctx, since)
	if err != nil {
		return RunnerMetricsSummary{}, err
	}
	stageRows, err := store.ListAutoRunStageMetricsRows(ctx, since)
	if err != nil {
		return RunnerMetricsSummary{}, err
	}

	summary := RunnerMetricsSummary{
		WindowDays:       windowDays,
		FailureBreakdown: []RunnerFailureBucket{},
		Templates:        []RunnerTemplateMetrics{},
		HotspotStages:    []RunnerStageMetrics{},
	}

	type tplAcc struct {
		metrics     RunnerTemplateMetrics
		durSumSec   float64
		durCount    int
		failBuckets map[string]int
	}
	tplMap := map[string]*tplAcc{}
	overallFails := map[string]int{}
	var overallDurSum float64
	var overallDurCount int

	for _, r := range runRows {
		tplID := r.TemplateID
		if tplID == "" {
			tplID = "custom"
		}
		acc, ok := tplMap[tplID]
		if !ok {
			acc = &tplAcc{
				metrics:     RunnerTemplateMetrics{TemplateID: tplID},
				failBuckets: map[string]int{},
			}
			tplMap[tplID] = acc
		}

		summary.TotalRuns++
		acc.metrics.TotalRuns++

		if r.AttemptCount > 1 {
			summary.RetriedRuns++
			acc.metrics.RetriedRuns++
		}

		switch r.Status {
		case "succeeded":
			summary.Succeeded++
			acc.metrics.Succeeded++
		case "needs_review":
			summary.NeedsReview++
			acc.metrics.NeedsReview++
		case "failed":
			summary.Failed++
			acc.metrics.Failed++
			cat := r.FailureCategory
			if cat == "" && strings.TrimSpace(r.ErrorMsg) != "" {
				cat = runner.ClassifyExecutionError(r.ErrorMsg, "")
			}
			if cat == "" {
				cat = runner.FailureExecutionError
			}
			overallFails[cat]++
			acc.failBuckets[cat]++
		case "canceled":
			summary.Canceled++
			acc.metrics.Canceled++
		default:
			summary.Active++
			acc.metrics.Active++
		}

		// 过滤超过 7 天的异常长耗时样本（如历史进程挂死），避免污染平均耗时统计。
		if r.StartedAt != nil && r.FinishedAt != nil && r.FinishedAt.After(*r.StartedAt) {
			sec := r.FinishedAt.Sub(*r.StartedAt).Seconds()
			if sec > 0 && sec < 86400*7 {
				overallDurSum += sec
				overallDurCount++
				acc.durSumSec += sec
				acc.durCount++
			}
		}
	}

	summary.CompletedRuns = summary.Succeeded + summary.NeedsReview + summary.Failed
	if summary.CompletedRuns > 0 {
		summary.SuccessRate = math.Round(float64(summary.Succeeded)*1000.0/float64(summary.CompletedRuns)) / 10.0
	}
	if overallDurCount > 0 {
		summary.AvgDurationSec = int(math.Round(overallDurSum / float64(overallDurCount)))
	}
	summary.FailureBreakdown = sortFailureBuckets(overallFails)

	for _, acc := range tplMap {
		m := acc.metrics
		m.CompletedRuns = m.Succeeded + m.NeedsReview + m.Failed
		if m.CompletedRuns > 0 {
			m.SuccessRate = math.Round(float64(m.Succeeded)*1000.0/float64(m.CompletedRuns)) / 10.0
		}
		if acc.durCount > 0 {
			m.AvgDurationSec = int(math.Round(acc.durSumSec / float64(acc.durCount)))
		}
		m.FailureBreakdown = sortFailureBuckets(acc.failBuckets)
		if len(m.FailureBreakdown) > 0 {
			m.TopFailureCategory = m.FailureBreakdown[0].Category
			m.TopFailureLabel = m.FailureBreakdown[0].Label
		}
		summary.Templates = append(summary.Templates, m)
	}
	sort.Slice(summary.Templates, func(i, j int) bool {
		if summary.Templates[i].TotalRuns != summary.Templates[j].TotalRuns {
			return summary.Templates[i].TotalRuns > summary.Templates[j].TotalRuns
		}
		return summary.Templates[i].TemplateID < summary.Templates[j].TemplateID
	})

	type stageAcc struct {
		metrics   RunnerStageMetrics
		durSumSec float64
		durCount  int
	}
	stageMap := map[string]*stageAcc{}
	for _, st := range stageRows {
		if st.Stage == "" || st.Status == "pending" || st.Status == "skipped" {
			continue
		}
		acc, ok := stageMap[st.Stage]
		if !ok {
			acc = &stageAcc{metrics: RunnerStageMetrics{Stage: st.Stage}}
			stageMap[st.Stage] = acc
		}
		acc.metrics.Total++
		switch st.Status {
		case "passed":
			acc.metrics.Passed++
		case "failed":
			acc.metrics.Failed++
		}
		if st.StartedAt != nil && st.FinishedAt != nil && st.FinishedAt.After(*st.StartedAt) {
			sec := st.FinishedAt.Sub(*st.StartedAt).Seconds()
			if sec > 0 && sec < 86400*7 {
				acc.durSumSec += sec
				acc.durCount++
			}
		}
	}
	for _, acc := range stageMap {
		m := acc.metrics
		if acc.durCount > 0 {
			m.AvgDurationSec = int(math.Round(acc.durSumSec / float64(acc.durCount)))
		}
		if m.Failed > 0 || m.AvgDurationSec > 0 {
			summary.HotspotStages = append(summary.HotspotStages, m)
		}
	}
	sort.Slice(summary.HotspotStages, func(i, j int) bool {
		if summary.HotspotStages[i].Failed != summary.HotspotStages[j].Failed {
			return summary.HotspotStages[i].Failed > summary.HotspotStages[j].Failed
		}
		if summary.HotspotStages[i].AvgDurationSec != summary.HotspotStages[j].AvgDurationSec {
			return summary.HotspotStages[i].AvgDurationSec > summary.HotspotStages[j].AvgDurationSec
		}
		return summary.HotspotStages[i].Stage < summary.HotspotStages[j].Stage
	})
	if len(summary.HotspotStages) > 6 {
		summary.HotspotStages = summary.HotspotStages[:6]
	}

	return summary, nil
}

func sortFailureBuckets(counts map[string]int) []RunnerFailureBucket {
	if len(counts) == 0 {
		return []RunnerFailureBucket{}
	}
	out := make([]RunnerFailureBucket, 0, len(counts))
	for cat, cnt := range counts {
		if cnt <= 0 {
			continue
		}
		lbl := runner.FailureCategoryLabel(cat)
		if lbl == "" {
			lbl = cat
		}
		out = append(out, RunnerFailureBucket{
			Category: cat,
			Label:    lbl,
			Count:    cnt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Category < out[j].Category
	})
	return out
}
