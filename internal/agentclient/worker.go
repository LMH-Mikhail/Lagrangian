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

// WorkerConfig configures remote autonomous task claiming and execution on a workstation.
type WorkerConfig struct {
	ServerURL       string
	Token           string
	WorkstationID   string
	RunnerID        string
	WorktreeBaseDir string
}

// WorkerRunResult reports the outcome of one claim-execute-report cycle.
type WorkerRunResult struct {
	Claimed bool
	RunID   string
	Outcome runner.ExecuteOutcome
}

// ClaimAndExecuteOnce polls the server for one eligible remote_worker AutoRun
// assigned to this workstation, runs the shared 8-stage pipeline locally in an
// isolated git worktree, and reports the full stage log and result back.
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
