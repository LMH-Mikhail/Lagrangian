// repos.go 实现远端工作站拉取权威仓库扫描配置，以及认领、本地执行并回传 Safe Git 分支作业的 HTTP 客户端逻辑。
package agentclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/gitops"
)

// BranchJobRunResult 汇总单次远端分支作业「认领 → 执行 → 上报」闭环的处理结果。
type BranchJobRunResult struct {
	Claimed   bool
	JobID     string
	Operation string
	RepoName  string
	Status    string
	ErrorMsg  string
}

// FetchRemoteWorkspaceConfig 从服务端拉取当前工作站权威生效的仓库扫描目录配置；
// 返回 (配置, 服务端是否已配置有效根目录, 错误)。404 表示尚未配置，视为无错误回退本地默认。
func FetchRemoteWorkspaceConfig(ctx context.Context, cfg Config, httpClient *http.Client) (domain.WorkstationWorkspaceConfig, bool, error) {
	cfg.Normalize()
	if cfg.ServerURL == "" || cfg.WorkstationID == "" {
		return domain.WorkstationWorkspaceConfig{}, false, nil
	}
	endpoint := cfg.ServerURL + "/api/v1/workstations/" + url.PathEscape(cfg.WorkstationID) + "/workspace-config"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return domain.WorkstationWorkspaceConfig{}, false, err
	}
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return domain.WorkstationWorkspaceConfig{}, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return domain.WorkstationWorkspaceConfig{}, false, nil
	}
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return domain.WorkstationWorkspaceConfig{}, false, fmt.Errorf("fetch workspace config HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var decoded domain.WorkstationWorkspaceConfig
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return domain.WorkstationWorkspaceConfig{}, false, err
	}
	return decoded, len(decoded.Roots) > 0, nil
}

// ClaimAndExecuteBranchJobOnce 向服务端认领一条归属本工作站的最早排队 BranchActionJob，
// 在本机通过 gitops.ExecuteBranchJob 按 Safe Git 原则执行，并将日志、状态与最新仓库快照回传服务端。
func ClaimAndExecuteBranchJobOnce(ctx context.Context, cfg Config, httpClient *http.Client) (BranchJobRunResult, error) {
	cfg.Normalize()
	if cfg.ServerURL == "" {
		return BranchJobRunResult{}, fmt.Errorf("server_url 不能为空")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	claimBody, _ := json.Marshal(map[string]string{"workstation_id": cfg.WorkstationID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.ServerURL+"/api/v1/repos/jobs/claim", bytes.NewReader(claimBody))
	if err != nil {
		return BranchJobRunResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return BranchJobRunResult{}, fmt.Errorf("认领分支操作任务失败: %w", err)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return BranchJobRunResult{}, fmt.Errorf("认领分支操作返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var decoded struct {
		Job *domain.BranchActionJob `json:"job"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return BranchJobRunResult{}, fmt.Errorf("解析分支操作任务失败: %w", err)
	}
	if decoded.Job == nil {
		return BranchJobRunResult{Claimed: false}, nil
	}

	job := *decoded.Job
	out, updatedRepos, execErr := gitops.ExecuteBranchJob(ctx, job)
	status := "succeeded"
	errMsg := ""
	if execErr != nil {
		status = "failed"
		errMsg = execErr.Error()
	}

	reportBody, _ := json.Marshal(map[string]any{
		"workstation_id": cfg.WorkstationID,
		"status":         status,
		"output":         out,
		"error_msg":      errMsg,
		"updated_repos":  updatedRepos,
	})
	repReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		cfg.ServerURL+"/api/v1/repos/jobs/"+url.PathEscape(job.ID)+"/report",
		bytes.NewReader(reportBody),
	)
	if err != nil {
		return BranchJobRunResult{Claimed: true, JobID: job.ID, Operation: job.Operation, RepoName: job.RepoName, Status: status, ErrorMsg: errMsg}, err
	}
	repReq.Header.Set("Content-Type", "application/json")
	if cfg.Token != "" {
		repReq.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	repResp, err := httpClient.Do(repReq)
	if err != nil {
		return BranchJobRunResult{Claimed: true, JobID: job.ID, Operation: job.Operation, RepoName: job.RepoName, Status: status, ErrorMsg: errMsg}, fmt.Errorf("上报分支操作结果失败: %w", err)
	}
	repRaw, _ := io.ReadAll(io.LimitReader(repResp.Body, 2<<20))
	_ = repResp.Body.Close()
	if repResp.StatusCode >= 400 {
		return BranchJobRunResult{Claimed: true, JobID: job.ID, Operation: job.Operation, RepoName: job.RepoName, Status: status, ErrorMsg: errMsg},
			fmt.Errorf("上报分支操作返回 HTTP %d: %s", repResp.StatusCode, strings.TrimSpace(string(repRaw)))
	}

	return BranchJobRunResult{
		Claimed:   true,
		JobID:     job.ID,
		Operation: job.Operation,
		RepoName:  job.RepoName,
		Status:    status,
		ErrorMsg:  errMsg,
	}, nil
}
