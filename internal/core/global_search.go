// 本文件提供跨任务、进展、知识库与 AI 对话的全局聚合搜索入口，
// 以及针对 AI 对话线程的批量忽略、批量关联任务与历史归类状态对账用例。
package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// GlobalSearch 在任务、进展、知识库文档与 AI 对话间执行跨模块聚合检索，每组最多返回 limitPerGroup 条。
func (s *Service) GlobalSearch(ctx context.Context, query string, limitPerGroup int) (storage.GlobalSearchResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return storage.GlobalSearchResult{}, err
	}
	return store.GlobalSearch(ctx, query, limitPerGroup)
}

// BatchAgentThreadActionInput 定义 AI 对话批量操作请求参数。
type BatchAgentThreadActionInput struct {
	Action    string   `json:"action"` // "ignore" | "link" | "reconcile"
	ThreadIDs []string `json:"thread_ids"`
	TaskID    string   `json:"task_id,omitempty"`
}

// BatchAgentThreadActionResult 返回批量对话操作实际处理成功条数或历史状态对账修复条数。
type BatchAgentThreadActionResult struct {
	Action     string `json:"action"`
	Processed  int    `json:"processed"`
	Reconciled int64  `json:"reconciled,omitempty"`
}

// BatchAgentThreadAction 执行 AI 对话批量处理：
//   - reconcile：批量对账修复历史已忽略/已关联对话的 triage_state；
//   - ignore：批量将指定对话标记为忽略；
//   - link：校验目标任务存在后将指定对话批量关联至该任务。
func (s *Service) BatchAgentThreadAction(ctx context.Context, in BatchAgentThreadActionInput) (BatchAgentThreadActionResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return BatchAgentThreadActionResult{}, err
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "reconcile":
		n, rerr := store.ReconcileAgentThreadTriageStates(ctx)
		if rerr != nil {
			return BatchAgentThreadActionResult{}, rerr
		}
		return BatchAgentThreadActionResult{Action: action, Reconciled: n}, nil
	case "ignore":
		processed := 0
		for _, id := range in.ThreadIDs {
			tid := strings.TrimSpace(id)
			if tid == "" {
				continue
			}
			if err := store.IgnoreAgentThread(ctx, tid); err == nil {
				processed++
			}
		}
		return BatchAgentThreadActionResult{Action: action, Processed: processed}, nil
	case "link":
		taskID := strings.TrimSpace(in.TaskID)
		if taskID == "" {
			return BatchAgentThreadActionResult{}, fmt.Errorf("%w: 批量关联对话必须指定目标任务", ErrValidation)
		}
		if _, err := store.GetTask(ctx, taskID); err != nil {
			return BatchAgentThreadActionResult{}, err
		}
		processed := 0
		for _, id := range in.ThreadIDs {
			tid := strings.TrimSpace(id)
			if tid == "" {
				continue
			}
			if err := store.LinkTaskAgentThread(ctx, taskID, tid); err == nil {
				processed++
			}
		}
		return BatchAgentThreadActionResult{Action: action, Processed: processed}, nil
	default:
		return BatchAgentThreadActionResult{}, fmt.Errorf("%w: 不支持的批量操作 %q", ErrValidation, in.Action)
	}
}
