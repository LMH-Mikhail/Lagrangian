// worker.go 实现远端工作节点（remote_worker）轮询认领自主执行任务（AutoRun）、
// 在本机隔离 Git Worktree 中复用共享 runner 引擎执行，并将完整阶段结果回传服务端的闭环逻辑。
package agentclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/runner"
)

// WorkerConfig 配置远端工作节点认领与执行自主任务所需的服务端连接、身份与 Worktree 目录。
type WorkerConfig struct {
	ServerURL       string
	Token           string
	WorkstationID   string
	RunnerID        string
	WorktreeBaseDir string
}

// WorkerRunResult 记录单次「认领 → 执行 → 回传」周期的认领状态、运行 ID 与完整执行产出。
type WorkerRunResult struct {
	Claimed bool
	RunID   string
	Outcome runner.ExecuteOutcome
}

// ClaimAndExecuteOnce 向服务端轮询认领一条分配给本工作站的待执行 AutoRun，
// 在本机隔离 Git Worktree 中运行与服务端一致的 runner.Execute 流水线，并将最终阶段日志与交付元数据回传服务端。
func ClaimAndExecuteOnce(ctx context.Context, cfg WorkerConfig, client *http.Client) (WorkerRunResult, error) {
	serverURL := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if serverURL == "" {
		return WorkerRunResult{}, fmt.Errorf("server_url 不能为空")
	}
	wsID := strings.TrimSpace(cfg.WorkstationID)
	if wsID == "" {
		hostname, _ := os.Hostname()
		if strings.TrimSpace(hostname) == "" {
			hostname = "workstation"
		}
		wsID = "ws:" + strings.ToLower(strings.TrimSpace(hostname))
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	claimPayload, _ := json.Marshal(map[string]string{
		"workstation_id": wsID,
		"runner_id":      strings.TrimSpace(cfg.RunnerID),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL+"/api/v1/runner/claim", bytes.NewReader(claimPayload))
	if err != nil {
		return WorkerRunResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(cfg.Token); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return WorkerRunResult{}, fmt.Errorf("认领任务请求失败: %w", err)
	}
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return WorkerRunResult{}, fmt.Errorf("认领任务返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawBody)))
	}

	var claimResp struct {
		Claimed *domain.ClaimedAutoRun `json:"claimed"`
	}
	if err := json.Unmarshal(rawBody, &claimResp); err != nil {
		return WorkerRunResult{}, fmt.Errorf("解析认领响应失败: %w", err)
	}
	if claimResp.Claimed == nil {
		return WorkerRunResult{Claimed: false}, nil
	}

	claimed := claimResp.Claimed
	wtDir := strings.TrimSpace(cfg.WorktreeBaseDir)
	if wtDir == "" {
		home, _ := os.UserHomeDir()
		if home != "" {
			wtDir = filepath.Join(home, ".lagrangian", "worktrees")
		} else {
			wtDir = filepath.Join(os.TempDir(), "lagrangian-worktrees")
		}
	}

	outcome := runner.Execute(ctx, runner.ExecuteOptions{
		Run:               claimed.Run,
		Template:          claimed.Template,
		Runner:            claimed.Runner,
		ExtraContext:      claimed.Context,
		StagedFiles:       claimed.StagedFiles,
		WorktreeBaseDir:   wtDir,
		ResumeFromSeq:     claimed.ResumeFromSeq,
		ResumeTranscript:  claimed.ResumeTranscript,
		ResolvedDecisions: claimed.ResolvedDecisions,
	})

	reportPayload, err := json.Marshal(map[string]any{
		"workstation_id": wsID,
		"outcome":        outcome,
	})
	if err != nil {
		return WorkerRunResult{Claimed: true, RunID: claimed.Run.ID, Outcome: outcome}, err
	}
	reportReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		serverURL+"/api/v1/runner/runs/"+claimed.Run.ID+"/report",
		bytes.NewReader(reportPayload),
	)
	if err != nil {
		return WorkerRunResult{Claimed: true, RunID: claimed.Run.ID, Outcome: outcome}, err
	}
	reportReq.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(cfg.Token); tok != "" {
		reportReq.Header.Set("Authorization", "Bearer "+tok)
	}
	reportResp, err := client.Do(reportReq)
	if err != nil {
		return WorkerRunResult{Claimed: true, RunID: claimed.Run.ID, Outcome: outcome}, fmt.Errorf("回传执行结果失败: %w", err)
	}
	repBody, _ := io.ReadAll(io.LimitReader(reportResp.Body, 4<<20))
	_ = reportResp.Body.Close()
	if reportResp.StatusCode >= 400 {
		return WorkerRunResult{Claimed: true, RunID: claimed.Run.ID, Outcome: outcome}, fmt.Errorf("回传执行结果返回 HTTP %d: %s", reportResp.StatusCode, strings.TrimSpace(string(repBody)))
	}

	return WorkerRunResult{
		Claimed: true,
		RunID:   claimed.Run.ID,
		Outcome: outcome,
	}, nil
}
