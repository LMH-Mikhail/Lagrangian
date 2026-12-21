package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

func (s *Service) GlobalSearch(ctx context.Context, query string, limitPerGroup int) (storage.GlobalSearchResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return storage.GlobalSearchResult{}, err
	}
	return store.GlobalSearch(ctx, query, limitPerGroup)
}

type BatchAgentThreadActionInput struct {
	Action    string   `json:"action"` // "ignore" | "link" | "reconcile"
	ThreadIDs []string `json:"thread_ids"`
	TaskID    string   `json:"task_id,omitempty"`
}

type BatchAgentThreadActionResult struct {
	Action     string `json:"action"`
	Processed  int    `json:"processed"`
	Reconciled int64  `json:"reconciled,omitempty"`
}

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
