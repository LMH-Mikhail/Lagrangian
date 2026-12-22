// Package gitops 实现纯 Go 封装的 Git 工作区仓库发现、状态巡检、分支名安全校验
// 以及 Safe Git 预览/执行分支操作，由 lagrangian-server（本地执行）与 lagrangian-agent（远端工作站）共用。
// Safe Git 核心安全原则：
// 1. 严禁强制推送（force push）与破坏性 reset/clean，所有推送均使用普通 `push -u`；
// 2. 切换或新建分支前强制检查工作区干净（ensureCleanWorktree），存在未提交改动立即中止，绝不覆盖用户本地修改；
// 3. 严格校验分支与引用名（ValidateRefName），防止 `-` 前缀参数注入及非法 Git 引用序列；
// 4. 所有 Git 子进程注入 `GIT_TERMINAL_PROMPT=0` 并附超时控制，杜绝守护进程因等待交互式密码而卡死。
package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// DefaultExcludes 定义扫描工作区 Git 仓库时默认跳过的高噪/构建产物目录。
var DefaultExcludes = []string{
	".git",
	"node_modules",
	"vendor",
	".venv",
	".venv-desktop",
	".idea",
	".vscode",
	"dist",
	"build",
	"target",
	"__pycache__",
}

// DiscoveredRepo 表示扫描目录树发现的单个 Git 仓库定位信息（已做符号链接归一化去重）。
type DiscoveredRepo struct {
	RootPath string
	RepoPath string
	RelPath  string
	Name     string
}

func expandHome(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// DiscoverRepositories 在给定根目录集合下按最大递归深度（收敛至 1..10）发现全部 Git 仓库，
// 同时兼容常规 `.git` 目录与 Git Worktree 的 `.git` 指针文件，并跳过隐藏目录及排除列表。
func DiscoverRepositories(roots []string, maxDepth int, exclude []string) []DiscoveredRepo {
	if maxDepth <= 0 {
		maxDepth = 5
	}
	if maxDepth > 10 {
		maxDepth = 10
	}
	exSet := map[string]bool{}
	if len(exclude) == 0 {
		exclude = DefaultExcludes
	}
	for _, name := range exclude {
		if n := strings.TrimSpace(name); n != "" {
			exSet[n] = true
		}
	}

	seen := map[string]bool{}
	var out []DiscoveredRepo

	for _, rawRoot := range roots {
		expanded := expandHome(rawRoot)
		if expanded == "" {
			continue
		}
		absRoot, err := filepath.Abs(expanded)
		if err != nil {
			continue
		}
		info, err := os.Stat(absRoot)
		if err != nil || !info.IsDir() {
			continue
		}
		rootClean := filepath.Clean(absRoot)
		rootDepth := pathDepth(rootClean)

		_ = filepath.WalkDir(rootClean, func(current string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if !d.IsDir() {
				return nil
			}
			cleanCur := filepath.Clean(current)
			depth := pathDepth(cleanCur) - rootDepth
			if cleanCur != rootClean {
				base := filepath.Base(cleanCur)
				if exSet[base] || strings.HasPrefix(base, ".") {
					return filepath.SkipDir
				}
			}

			gitMeta := filepath.Join(cleanCur, ".git")
			if _, statErr := os.Stat(gitMeta); statErr == nil {
				resolved, err := filepath.EvalSymlinks(cleanCur)
				if err != nil {
					resolved = cleanCur
				}
				if !seen[resolved] {
					seen[resolved] = true
					rel, err := filepath.Rel(rootClean, cleanCur)
					if err != nil || rel == "." {
						rel = filepath.Base(cleanCur)
					}
					out = append(out, DiscoveredRepo{
						RootPath: rootClean,
						RepoPath: resolved,
						RelPath:  filepath.ToSlash(rel),
						Name:     filepath.Base(resolved),
					})
				}
				// Continue scanning nested directories only if below maxDepth (for workspaces containing nested repos)
			}

			if depth >= maxDepth {
				return filepath.SkipDir
			}
			return nil
		})
	}

	sort.Slice(out, func(i, j int) bool {
		li, lj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].RepoPath < out[j].RepoPath
	})
	return out
}

func pathDepth(p string) int {
	p = filepath.Clean(p)
	if p == "/" || p == "." {
		return 0
	}
	return strings.Count(p, string(os.PathSeparator))
}

// ScanWorkspace 发现并并发（并发上限 8）巡检 roots 下的全部 Git 仓库状态快照。
func ScanWorkspace(ctx context.Context, workstationID string, roots []string, maxDepth int, exclude []string) []domain.WorkspaceRepo {
	discovered := DiscoverRepositories(roots, maxDepth, exclude)
	if len(discovered) == 0 {
		return []domain.WorkspaceRepo{}
	}
	results := make([]domain.WorkspaceRepo, len(discovered))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, d := range discovered {
		wg.Add(1)
		go func(idx int, item DiscoveredRepo) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			results[idx] = InspectRepository(ctx, workstationID, item.RepoPath, item.RelPath)
		}(i, d)
	}
	wg.Wait()
	return results
}

// runGit 在 repoPath 上执行单条非交互式 Git 命令（禁用终端凭据提示并强制超时保护）。
func runGit(ctx context.Context, repoPath string, timeout time.Duration, args ...string) (string, string, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	full := append([]string{"-C", repoPath}, args...)
	cmd := exec.CommandContext(cctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return strings.TrimRight(stdout.String(), "\r\n"), strings.TrimSpace(stderr.String()), err
}

// InspectRepository 读取单个仓库的当前分支（兼容未提交的 unborn HEAD 与 detached HEAD）、
// 脏文件计数、上游领先/落后提交数、最新提交元信息、origin 地址及本地/远端分支列表。
func InspectRepository(ctx context.Context, workstationID, repoPath, relPath string) domain.WorkspaceRepo {
	now := time.Now().UTC()
	name := filepath.Base(strings.TrimSpace(repoPath))
	if strings.TrimSpace(relPath) == "" {
		relPath = name
	}
	repo := domain.WorkspaceRepo{
		WorkstationID:  strings.TrimSpace(workstationID),
		Name:           name,
		RelPath:        relPath,
		RepoPath:       strings.TrimSpace(repoPath),
		LocalBranches:  []string{},
		RemoteBranches: []string{},
		SyncedAt:       now,
		UpdatedAt:      now,
	}

	// 1. Current branch (fallback to symbolic-ref for unborn HEAD)
	branch, bErrOut, bErr := runGit(ctx, repoPath, 8*time.Second, "rev-parse", "--abbrev-ref", "HEAD")
	if bErr != nil {
		if sym, _, symErr := runGit(ctx, repoPath, 8*time.Second, "symbolic-ref", "--short", "HEAD"); symErr == nil && sym != "" {
			branch = sym
			bErr = nil
		}
	}
	if bErr != nil {
		if bErrOut != "" {
			repo.Error = bErrOut
		} else {
			repo.Error = bErr.Error()
		}
		return repo
	}
	if branch == "HEAD" {
		if shortSHA, _, err := runGit(ctx, repoPath, 8*time.Second, "rev-parse", "--short", "HEAD"); err == nil && shortSHA != "" {
			branch = "detached@" + shortSHA
		}
	}
	repo.Branch = branch

	// 2. Working tree dirty counts
	if porcelain, _, err := runGit(ctx, repoPath, 8*time.Second, "status", "--porcelain=v1"); err == nil {
		for _, line := range strings.Split(porcelain, "\n") {
			if len(line) < 2 {
				continue
			}
			if strings.HasPrefix(line, "??") {
				repo.Untracked++
				continue
			}
			if line[0] != ' ' && line[0] != '?' {
				repo.Staged++
			}
			if line[1] != ' ' && line[1] != '?' {
				repo.Modified++
			}
		}
		repo.Dirty = repo.Staged > 0 || repo.Modified > 0 || repo.Untracked > 0
	}

	// 3. Ahead / behind upstream
	if counts, _, err := runGit(ctx, repoPath, 8*time.Second, "rev-list", "--left-right", "--count", "@{upstream}...HEAD"); err == nil && counts != "" {
		fields := strings.Fields(counts)
		if len(fields) == 2 {
			repo.Behind, _ = strconv.Atoi(fields[0])
			repo.Ahead, _ = strconv.Atoi(fields[1])
		}
	}

	// 4. Last commit
	if logOut, _, err := runGit(ctx, repoPath, 8*time.Second, "log", "-1", "--format=%H%x1f%cI%x1f%s"); err == nil && logOut != "" {
		parts := strings.SplitN(logOut, "\x1f", 3)
		if len(parts) == 3 {
			repo.LastCommitSHA = strings.TrimSpace(parts[0])
			repo.LastCommitDate = strings.TrimSpace(parts[1])
			repo.LastCommitSubject = strings.TrimSpace(parts[2])
		}
	}

	// 5. Origin URL
	if remoteOut, _, err := runGit(ctx, repoPath, 5*time.Second, "remote", "get-url", "origin"); err == nil {
		repo.RemoteURL = strings.TrimSpace(remoteOut)
	}

	// 6. Local & remote branch lists
	if locOut, _, err := runGit(ctx, repoPath, 8*time.Second, "for-each-ref", "--format=%(refname:short)", "refs/heads"); err == nil && locOut != "" {
		for _, line := range strings.Split(locOut, "\n") {
			if t := strings.TrimSpace(line); t != "" {
				repo.LocalBranches = append(repo.LocalBranches, t)
			}
		}
		sort.Strings(repo.LocalBranches)
	}
	if remOut, _, err := runGit(ctx, repoPath, 8*time.Second, "for-each-ref", "--format=%(refname:short)", "refs/remotes"); err == nil && remOut != "" {
		seenRem := map[string]bool{}
		for _, line := range strings.Split(remOut, "\n") {
			t := strings.TrimSpace(line)
			if t == "" || strings.HasSuffix(t, "/HEAD") || !strings.Contains(t, "/") {
				continue
			}
			if !seenRem[t] {
				seenRem[t] = true
				repo.RemoteBranches = append(repo.RemoteBranches, t)
			}
		}
		sort.Strings(repo.RemoteBranches)
	}

	return repo
}

// ValidateRefName 校验 Git 分支/引用名合法性，拦截前导 `-` 引发的 CLI 选项注入及非法 Git 引用字符。
func ValidateRefName(name string) error {
	n := strings.TrimSpace(name)
	if n == "" {
		return errors.New("分支名称不能为空")
	}
	if strings.HasPrefix(n, "-") || strings.HasPrefix(n, "/") || strings.HasSuffix(n, "/") || strings.HasSuffix(n, ".") || strings.HasSuffix(n, ".lock") {
		return fmt.Errorf("分支名称格式无效: %q", n)
	}
	if strings.Contains(n, "..") || strings.Contains(n, "@{") || strings.Contains(n, "//") {
		return fmt.Errorf("分支名称包含非法序列: %q", n)
	}
	for _, r := range n {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return fmt.Errorf("分支名称包含非法字符: %q", n)
		}
	}
	return nil
}

// PlanBranchAction 根据操作类型生成确定性的 Safe Git 预览命令清单与可读说明，
// 供用户二次确认后再真正落盘执行（不含任何强推或破坏性命令）。
func PlanBranchAction(op, repoPath, repoName string, params domain.BranchActionParams, localBranches []string) (commands []string, description string, err error) {
	op = strings.TrimSpace(op)
	localSet := map[string]bool{}
	for _, b := range localBranches {
		localSet[strings.TrimSpace(b)] = true
	}
	switch op {
	case "fetch":
		if strings.TrimSpace(repoPath) == "" {
			return nil, "", errors.New("缺少仓库路径")
		}
		return []string{fmt.Sprintf("git -C %s fetch --prune", repoPath)}, fmt.Sprintf("刷新 %s 远端分支 (fetch --prune)", repoName), nil

	case "switch_existing":
		if strings.TrimSpace(repoPath) == "" {
			return nil, "", errors.New("缺少仓库路径")
		}
		target := strings.TrimSpace(params.TargetBranch)
		if err := ValidateRefName(target); err != nil {
			return nil, "", err
		}
		if localSet[target] {
			return []string{fmt.Sprintf("git -C %s switch %s", repoPath, target)}, fmt.Sprintf("切换 %s 到本地分支 %s", repoName, target), nil
		}
		if strings.Contains(target, "/") {
			localName := target[strings.Index(target, "/")+1:]
			if localSet[localName] {
				return []string{fmt.Sprintf("git -C %s switch %s", repoPath, localName)}, fmt.Sprintf("切换 %s 到本地分支 %s", repoName, localName), nil
			}
			return []string{fmt.Sprintf("git -C %s switch --track %s", repoPath, target)}, fmt.Sprintf("切换 %s 到远端跟踪分支 %s", repoName, target), nil
		}
		return []string{fmt.Sprintf("git -C %s switch %s", repoPath, target)}, fmt.Sprintf("切换 %s 到分支 %s", repoName, target), nil

	case "create_branch":
		if strings.TrimSpace(repoPath) == "" {
			return nil, "", errors.New("缺少仓库路径")
		}
		newBranch := strings.TrimSpace(params.TargetBranch)
		baseRef := strings.TrimSpace(params.BaseRef)
		if err := ValidateRefName(newBranch); err != nil {
			return nil, "", fmt.Errorf("新分支名称无效: %w", err)
		}
		if err := ValidateRefName(baseRef); err != nil {
			return nil, "", fmt.Errorf("基准分支无效: %w", err)
		}
		if localSet[newBranch] {
			return nil, "", fmt.Errorf("本地分支 %s 已存在", newBranch)
		}
		cmds := []string{fmt.Sprintf("git -C %s switch -c %s %s", repoPath, newBranch, baseRef)}
		desc := fmt.Sprintf("在 %s 基于 %s 创建新分支 %s", repoName, baseRef, newBranch)
		if params.PushRemote {
			remoteName := "origin"
			if idx := strings.Index(baseRef, "/"); idx > 0 {
				cand := baseRef[:idx]
				if cand != "feat" && cand != "fix" && cand != "chore" && cand != "release" {
					remoteName = cand
				}
			}
			cmds = append(cmds, fmt.Sprintf("git -C %s push -u %s %s", repoPath, remoteName, newBranch))
			desc += fmt.Sprintf(" 并推送至 %s", remoteName)
		}
		return cmds, desc, nil

	case "prepare_task":
		if len(params.Items) == 0 {
			return nil, "", errors.New("该任务没有可切换的本地仓库绑定")
		}
		cmds := make([]string, 0, len(params.Items))
		for _, item := range params.Items {
			if strings.TrimSpace(item.RepoPath) == "" {
				continue
			}
			if err := ValidateRefName(item.BranchName); err != nil {
				return nil, "", fmt.Errorf("仓库 %s 分支无效: %w", item.RepoName, err)
			}
			cmds = append(cmds, fmt.Sprintf("git -C %s switch %s", item.RepoPath, item.BranchName))
		}
		if len(cmds) == 0 {
			return nil, "", errors.New("任务绑定的仓库缺少有效的本地路径")
		}
		return cmds, fmt.Sprintf("一键切齐任务关联的 %d 个仓库分支", len(cmds)), nil

	default:
		return nil, "", fmt.Errorf("不支持的分支操作类型: %q", op)
	}
}

// ensureCleanWorktree 是 Safe Git 切分支前的前置红线检查：若工作区存在未提交改动则直接中止，防止丢失修改。
func ensureCleanWorktree(ctx context.Context, repoPath string) error {
	porcelain, stderr, err := runGit(ctx, repoPath, 10*time.Second, "status", "--porcelain=v1")
	if err != nil {
		if stderr != "" {
			return errors.New(stderr)
		}
		return err
	}
	if strings.TrimSpace(porcelain) != "" {
		return fmt.Errorf("仓库 %s 存在未提交改动，已中止分支切换以防丢失修改", filepath.Base(repoPath))
	}
	return nil
}

// ExecuteBranchJob 在本地 Git 仓库执行已确认的 Safe Git 分支作业（fetch / 切分支 / 建分支 / 批量切齐任务仓库），
// 每次切分支前强制校验工作区干净，且推送仅采用普通 `push -u`（严禁强推），返回合并日志与刷新后的仓库快照。
func ExecuteBranchJob(ctx context.Context, job domain.BranchActionJob) (string, []domain.WorkspaceRepo, error) {
	var logs []string
	var updated []domain.WorkspaceRepo

	execSwitch := func(repoPath, target string) error {
		if err := ensureCleanWorktree(ctx, repoPath); err != nil {
			return err
		}
		repo := InspectRepository(ctx, job.WorkstationID, repoPath, "")
		localSet := map[string]bool{}
		for _, b := range repo.LocalBranches {
			localSet[b] = true
		}
		var args []string
		if localSet[target] {
			args = []string{"switch", target}
		} else if strings.Contains(target, "/") {
			localName := target[strings.Index(target, "/")+1:]
			if localSet[localName] {
				args = []string{"switch", localName}
			} else {
				args = []string{"switch", "--track", target}
			}
		} else {
			// Check if matching remote branch exists (e.g. origin/<target>)
			matchedRemote := ""
			for _, rb := range repo.RemoteBranches {
				if idx := strings.Index(rb, "/"); idx > 0 && rb[idx+1:] == target {
					matchedRemote = rb
					break
				}
			}
			if matchedRemote != "" {
				args = []string{"switch", "--track", matchedRemote}
			} else {
				args = []string{"switch", target}
			}
		}
		stdout, stderr, err := runGit(ctx, repoPath, 60*time.Second, args...)
		if stdout != "" {
			logs = append(logs, stdout)
		}
		if stderr != "" {
			logs = append(logs, stderr)
		}
		if err != nil {
			if stderr != "" {
				return errors.New(stderr)
			}
			return err
		}
		return nil
	}

	switch job.Operation {
	case "fetch":
		stdout, stderr, err := runGit(ctx, job.RepoPath, 120*time.Second, "fetch", "--prune")
		if stdout != "" {
			logs = append(logs, stdout)
		}
		if stderr != "" {
			logs = append(logs, stderr)
		}
		if err != nil {
			if stderr != "" {
				return strings.Join(logs, "\n"), nil, errors.New(stderr)
			}
			return strings.Join(logs, "\n"), nil, err
		}
		updated = append(updated, InspectRepository(ctx, job.WorkstationID, job.RepoPath, ""))

	case "switch_existing":
		if err := ValidateRefName(job.Params.TargetBranch); err != nil {
			return "", nil, err
		}
		if err := execSwitch(job.RepoPath, strings.TrimSpace(job.Params.TargetBranch)); err != nil {
			return strings.Join(logs, "\n"), nil, err
		}
		updated = append(updated, InspectRepository(ctx, job.WorkstationID, job.RepoPath, ""))

	case "create_branch":
		newBranch := strings.TrimSpace(job.Params.TargetBranch)
		baseRef := strings.TrimSpace(job.Params.BaseRef)
		if err := ValidateRefName(newBranch); err != nil {
			return "", nil, err
		}
		if err := ValidateRefName(baseRef); err != nil {
			return "", nil, err
		}
		if err := ensureCleanWorktree(ctx, job.RepoPath); err != nil {
			return "", nil, err
		}
		stdout, stderr, err := runGit(ctx, job.RepoPath, 60*time.Second, "switch", "-c", newBranch, baseRef)
		if stdout != "" {
			logs = append(logs, stdout)
		}
		if stderr != "" {
			logs = append(logs, stderr)
		}
		if err != nil {
			if stderr != "" {
				return strings.Join(logs, "\n"), nil, errors.New(stderr)
			}
			return strings.Join(logs, "\n"), nil, err
		}
		if job.Params.PushRemote {
			remoteName := "origin"
			if idx := strings.Index(baseRef, "/"); idx > 0 {
				cand := baseRef[:idx]
				if out, _, rerr := runGit(ctx, job.RepoPath, 5*time.Second, "remote"); rerr == nil {
					for _, rm := range strings.Split(out, "\n") {
						if strings.TrimSpace(rm) == cand {
							remoteName = cand
							break
						}
					}
				}
			}
			pOut, pErrStr, pErr := runGit(ctx, job.RepoPath, 120*time.Second, "push", "-u", remoteName, newBranch)
			if pOut != "" {
				logs = append(logs, pOut)
			}
			if pErrStr != "" {
				logs = append(logs, pErrStr)
			}
			if pErr != nil {
				updated = append(updated, InspectRepository(ctx, job.WorkstationID, job.RepoPath, ""))
				if pErrStr != "" {
					return strings.Join(logs, "\n"), updated, fmt.Errorf("本地分支已创建，但推送失败: %s", pErrStr)
				}
				return strings.Join(logs, "\n"), updated, fmt.Errorf("本地分支已创建，但推送失败: %w", pErr)
			}
		}
		updated = append(updated, InspectRepository(ctx, job.WorkstationID, job.RepoPath, ""))

	case "prepare_task":
		var errs []string
		for _, item := range job.Params.Items {
			rp := strings.TrimSpace(item.RepoPath)
			br := strings.TrimSpace(item.BranchName)
			if rp == "" || br == "" {
				continue
			}
			if err := ValidateRefName(br); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", item.RepoName, err))
				continue
			}
			if err := execSwitch(rp, br); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", item.RepoName, err))
				continue
			}
			logs = append(logs, fmt.Sprintf("✓ %s -> %s", item.RepoName, br))
			updated = append(updated, InspectRepository(ctx, job.WorkstationID, rp, ""))
		}
		if len(errs) > 0 {
			return strings.Join(logs, "\n"), updated, errors.New(strings.Join(errs, "；"))
		}

	default:
		return "", nil, fmt.Errorf("不支持的分支操作: %q", job.Operation)
	}

	return strings.TrimSpace(strings.Join(logs, "\n")), updated, nil
}
