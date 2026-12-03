package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

type workspaceRepoEntry struct {
	RepoName         string
	RepoPath         string
	BaseBranch       string
	WorkBranch       string
	WorkBranches     []string
	BranchResults    []domain.RunBranchResult
	WorkDir          string
	BaselineHEAD     string
	BaselineBranches map[string]string
	BaselineStatus   string
	CommitSHA        string
	DiffSummary      string
}

type workspaceSet struct {
	RootDir        string
	FallbackBranch string
	Repos          []workspaceRepoEntry
	IsMulti        bool
	TempDir        string // readonly multi-repo symlink wrapper dir
}

func initWorkspaceSet(ctx context.Context, opts ExecuteOptions, c domain.RunContract) workspaceSet {
	var rawTargets []domain.RunRepoTarget
	seen := map[string]bool{}
	for _, rt := range c.Repos {
		rp := strings.TrimSpace(rt.RepoPath)
		if rp == "" || seen[rp] {
			continue
		}
		seen[rp] = true
		name := strings.TrimSpace(rt.RepoName)
		if name == "" {
			name = filepath.Base(strings.TrimRight(rp, "/"))
		}
		rawTargets = append(rawTargets, domain.RunRepoTarget{
			RepoName:     name,
			RepoPath:     rp,
			BaseBranch:   strings.TrimSpace(rt.BaseBranch),
			WorkBranch:   strings.TrimSpace(rt.WorkBranch),
			WorkBranches: append([]string(nil), rt.WorkBranches...),
			WorktreePath: strings.TrimSpace(rt.WorktreePath),
		})
	}
	if len(rawTargets) == 0 && strings.TrimSpace(opts.Run.RepoPath) != "" {
		rp := strings.TrimSpace(opts.Run.RepoPath)
		rawTargets = append(rawTargets, domain.RunRepoTarget{
			RepoName:     filepath.Base(strings.TrimRight(rp, "/")),
			RepoPath:     rp,
			BaseBranch:   strings.TrimSpace(opts.Run.BaseBranch),
			WorkBranch:   strings.TrimSpace(opts.Run.WorkBranch),
			WorktreePath: strings.TrimSpace(opts.Run.WorktreePath),
		})
	}

	ws := workspaceSet{
		IsMulti:        len(rawTargets) > 1,
		FallbackBranch: "ai/" + sanitizeBranchPart(opts.Run.ID),
		Repos:          make([]workspaceRepoEntry, 0, len(rawTargets)),
	}
	for _, rt := range rawTargets {
		entry := workspaceRepoEntry{
			RepoName:     rt.RepoName,
			RepoPath:     rt.RepoPath,
			BaseBranch:   rt.BaseBranch,
			WorkBranch:   rt.WorkBranch,
			WorkBranches: append([]string(nil), rt.WorkBranches...),
			WorkDir:      rt.RepoPath,
		}
		if rt.WorktreePath != "" {
			if st, err := os.Stat(rt.WorktreePath); err == nil && st.IsDir() {
				entry.WorkDir = rt.WorktreePath
			}
		}
		if stOut, err := runGit(ctx, rt.RepoPath, "status", "--porcelain"); err == nil {
			entry.BaselineStatus = stOut
		}
		ws.Repos = append(ws.Repos, entry)
	}

	if len(ws.Repos) == 1 {
		ws.RootDir = ws.Repos[0].WorkDir
	} else if len(ws.Repos) > 1 {
		if opts.Run.WorktreePath != "" {
			if st, err := os.Stat(opts.Run.WorktreePath); err == nil && st.IsDir() {
				ws.RootDir = opts.Run.WorktreePath
			}
		}
		if c.WorkspaceMode == "readonly" {
			roDir := filepath.Join(os.TempDir(), "lagrangian-ro-"+sanitizeBranchPart(opts.Run.ID))
			_ = os.RemoveAll(roDir)
			if err := os.MkdirAll(roDir, 0o755); err == nil {
				usedNames := map[string]int{}
				for _, r := range ws.Repos {
					linkName := uniqueSubdirName(r.RepoName, usedNames)
					_ = os.Symlink(r.RepoPath, filepath.Join(roDir, linkName))
				}
				ws.RootDir = roDir
				ws.TempDir = roDir
			}
		}
	}
	return ws
}

func uniqueSubdirName(base string, used map[string]int) string {
	clean := sanitizeBranchPart(base)
	if clean == "" {
		clean = "repo"
	}
	if _, exists := used[clean]; !exists {
		used[clean] = 1
		return clean
	}
	used[clean]++
	return fmt.Sprintf("%s-%d", clean, used[clean])
}

func (ws *workspaceSet) cleanupTemp() {
	if ws.TempDir != "" {
		_ = os.RemoveAll(ws.TempDir)
	}
}

func resolveGitStartRef(ctx context.Context, repoPath, baseBranch string) (string, error) {
	b := strings.TrimSpace(baseBranch)
	if b == "" {
		cur, err := runGit(ctx, repoPath, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			return "", fmt.Errorf("无法解析仓库当前分支: %w", err)
		}
		return cur, nil
	}
	// 1. Local branch
	if _, err := runGit(ctx, repoPath, "rev-parse", "--verify", "--quiet", "refs/heads/"+b); err == nil {
		return b, nil
	}
	// 2. Remote tracking branch origin/<branch> (common for managed mirrors)
	if _, err := runGit(ctx, repoPath, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+b); err == nil {
		return "origin/" + b, nil
	}
	// 3. Direct commit / tag / full ref (e.g. origin/main or SHA)
	if _, err := runGit(ctx, repoPath, "rev-parse", "--verify", "--quiet", b+"^{commit}"); err == nil {
		return b, nil
	}
	// 4. Best-effort fetch then re-check
	_, _ = runGit(ctx, repoPath, "fetch", "origin", b)
	if _, err := runGit(ctx, repoPath, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+b); err == nil {
		return "origin/" + b, nil
	}
	if _, err := runGit(ctx, repoPath, "rev-parse", "--verify", "--quiet", "FETCH_HEAD"); err == nil {
		return "FETCH_HEAD", nil
	}
	return "", fmt.Errorf("仓库 %s 中不存在基线分支 %q（本地与 origin 均未找到）", filepath.Base(repoPath), b)
}

func resolveReusedWorktreeBaseline(ctx context.Context, repoPath, workDir, baseBranch string) string {
	if strings.TrimSpace(baseBranch) != "" && strings.TrimSpace(repoPath) != "" {
		if startRef, err := resolveGitStartRef(ctx, repoPath, baseBranch); err == nil && startRef != "" {
			if mb, merr := runGit(ctx, workDir, "merge-base", "HEAD", startRef); merr == nil && strings.TrimSpace(mb) != "" {
				return strings.TrimSpace(mb)
			}
			if h, herr := runGit(ctx, workDir, "rev-parse", startRef); herr == nil && strings.TrimSpace(h) != "" {
				return strings.TrimSpace(h)
			}
		}
	}
	if h, herr := runGit(ctx, workDir, "rev-parse", "HEAD"); herr == nil {
		return strings.TrimSpace(h)
	}
	return ""
}

func (ws *workspaceSet) prepareWorktrees(ctx context.Context, opts ExecuteOptions, currentBranch string) (workBranch, worktreePath, summary string, err error) {
	if len(ws.Repos) == 0 {
		return "", "", "", fmt.Errorf("worktree 模式必须提供至少一个有效的本地 Git 仓库路径")
	}
	fallback := strings.TrimSpace(currentBranch)
	if fallback == "" {
		fallback = "ai/" + sanitizeBranchPart(opts.Run.ID)
	}
	if IsProtectedBranch(fallback) {
		return "", "", "", fmt.Errorf("禁止在受保护分支 %q 上执行自主修改", fallback)
	}
	ws.FallbackBranch = fallback

	wtBase := strings.TrimSpace(opts.WorktreeBaseDir)
	if wtBase == "" {
		wtBase = filepath.Join(os.TempDir(), "lagrangian-worktrees")
	}
	if err := os.MkdirAll(wtBase, 0o755); err != nil {
		return "", "", "", fmt.Errorf("创建 worktree 根目录失败: %w", err)
	}

	// Single-repo fast path: detached HEAD worktree (zero branches pre-created)
	if !ws.IsMulti {
		r := &ws.Repos[0]
		r.BaselineBranches = snapshotLocalBranches(ctx, r.RepoPath)
		if existingWT := strings.TrimSpace(opts.Run.WorktreePath); existingWT != "" {
			if st, statErr := os.Stat(existingWT); statErr == nil && st.IsDir() {
				r.WorkDir = existingWT
				ws.RootDir = existingWT
				r.BaselineHEAD = resolveReusedWorktreeBaseline(ctx, r.RepoPath, existingWT, r.BaseBranch)
				curBr, _ := runGit(ctx, existingWT, "rev-parse", "--abbrev-ref", "HEAD")
				if curBr != "" && curBr != "HEAD" {
					r.WorkBranch = curBr
				} else {
					r.WorkBranch = ""
				}
				return r.WorkBranch, existingWT, fmt.Sprintf("已复用隔离工作区（%s）", existingWT), nil
			}
		}
		startRef, rerr := resolveGitStartRef(ctx, r.RepoPath, r.BaseBranch)
		if rerr != nil {
			return "", "", "", rerr
		}
		if r.BaseBranch == "" {
			r.BaseBranch = startRef
		}
		wtPath := filepath.Join(wtBase, sanitizeBranchPart(opts.Run.ID))
		_ = os.RemoveAll(wtPath)
		_, _ = runGit(ctx, r.RepoPath, "worktree", "prune")
		if _, gerr := runGit(ctx, r.RepoPath, "worktree", "add", "--detach", wtPath, startRef); gerr != nil {
			return "", "", "", fmt.Errorf("创建隔离 git worktree 失败: %w", gerr)
		}
		if h, herr := runGit(ctx, wtPath, "rev-parse", "HEAD"); herr == nil {
			r.BaselineHEAD = strings.TrimSpace(h)
		}
		r.WorkDir = wtPath
		r.WorkBranch = ""
		ws.RootDir = wtPath
		return "", wtPath, fmt.Sprintf("已按基线 %s 检出隔离工作区（未预建分支，%s）", r.BaseBranch, wtPath), nil
	}

	// Multi-repo coordinated workspace: detached HEAD per-repo worktrees (zero branches pre-created)
	jointDir := strings.TrimSpace(opts.Run.WorktreePath)
	if jointDir == "" {
		jointDir = filepath.Join(wtBase, sanitizeBranchPart(opts.Run.ID)+"-workspace")
	}
	if err := os.MkdirAll(jointDir, 0o755); err != nil {
		return "", "", "", fmt.Errorf("创建多仓联合工作区目录失败: %w", err)
	}

	usedNames := map[string]int{}
	var createdParts []string
	var detectedBranch string
	for i := range ws.Repos {
		r := &ws.Repos[i]
		r.BaselineBranches = snapshotLocalBranches(ctx, r.RepoPath)
		subName := uniqueSubdirName(r.RepoName, usedNames)
		subWT := filepath.Join(jointDir, subName)
		if st, statErr := os.Stat(filepath.Join(subWT, ".git")); statErr == nil && st != nil {
			r.WorkDir = subWT
			r.BaselineHEAD = resolveReusedWorktreeBaseline(ctx, r.RepoPath, subWT, r.BaseBranch)
			curBr, _ := runGit(ctx, subWT, "rev-parse", "--abbrev-ref", "HEAD")
			if curBr != "" && curBr != "HEAD" {
				r.WorkBranch = curBr
				if detectedBranch == "" {
					detectedBranch = curBr
				}
			} else {
				r.WorkBranch = ""
			}
			createdParts = append(createdParts, fmt.Sprintf("%s(复用)", r.RepoName))
			continue
		}
		startRef, rerr := resolveGitStartRef(ctx, r.RepoPath, r.BaseBranch)
		if rerr != nil {
			return "", "", "", fmt.Errorf("仓库 %s 基线分支解析失败: %w", r.RepoName, rerr)
		}
		if r.BaseBranch == "" {
			r.BaseBranch = startRef
		}
		_ = os.RemoveAll(subWT)
		_, _ = runGit(ctx, r.RepoPath, "worktree", "prune")
		if _, gerr := runGit(ctx, r.RepoPath, "worktree", "add", "--detach", subWT, startRef); gerr != nil {
			return "", "", "", fmt.Errorf("为仓库 %s 创建隔离 git worktree 失败: %w", r.RepoName, gerr)
		}
		if h, herr := runGit(ctx, subWT, "rev-parse", "HEAD"); herr == nil {
			r.BaselineHEAD = strings.TrimSpace(h)
		}
		r.WorkDir = subWT
		r.WorkBranch = ""
		createdParts = append(createdParts, fmt.Sprintf("%s@%s", r.RepoName, r.BaseBranch))
	}
	ws.RootDir = jointDir
	return detectedBranch, jointDir, fmt.Sprintf("已创建 %d 仓协同工作区（分离头指针基线检出，未预建分支：%s）", len(ws.Repos), strings.Join(createdParts, ", ")), nil
}

func (ws *workspaceSet) describeForPrompt(ctx context.Context) string {
	if len(ws.Repos) == 0 {
		return ""
	}
	var b strings.Builder
	if !ws.IsMulti {
		if headOut, err := runGit(ctx, ws.Repos[0].WorkDir, "rev-parse", "--short", "HEAD"); err == nil {
			b.WriteString("- 基准提交: " + headOut + "（隔离工作区已按基线检出，尚未预先创建命名分支，可按步骤需要自行建分支）\n")
		}
		return b.String()
	}
	b.WriteString("\n## 多仓库协同工作区（当前工作目录包含以下多个独立 Git 仓库）\n")
	b.WriteString("各仓库均已按基线提交检出至独立隔离目录（detached HEAD，尚未预先创建命名分支）；请仅对确认需要修改的仓库按步骤要求创建新分支并提交，无需改动的仓库请勿创建多余分支：\n")
	usedNames := map[string]int{}
	for _, r := range ws.Repos {
		subName := uniqueSubdirName(r.RepoName, usedNames)
		headOut, _ := runGit(ctx, r.WorkDir, "rev-parse", "--short", "HEAD")
		b.WriteString(fmt.Sprintf("- 仓库 `%s`：子目录 `./%s`（绝对路径 `%s`，基线分支 `%s`，基准提交 `%s`）\n",
			r.RepoName, subName, r.WorkDir, r.BaseBranch, headOut))
	}
	return b.String()
}

func canonicalDirPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(trimmed); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(trimmed)
}

func snapshotLocalBranches(ctx context.Context, dir string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(dir) == "" {
		return out
	}
	raw, err := runGit(ctx, dir, "for-each-ref", "--format=%(refname:short)\t%(objectname)", "refs/heads")
	if err != nil || strings.TrimSpace(raw) == "" {
		return out
	}
	for _, line := range strings.Split(raw, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "\t", 2)
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			out[parts[0]] = parts[1]
		}
	}
	return out
}

func listLocalBranchesByDate(ctx context.Context, dir string, extraArgs ...string) [][2]string {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	args := []string{"for-each-ref", "--sort=-committerdate", "--format=%(refname:short)\t%(objectname)"}
	args = append(args, extraArgs...)
	args = append(args, "refs/heads")
	raw, err := runGit(ctx, dir, args...)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var out [][2]string
	for _, line := range strings.Split(raw, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "\t", 2)
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			out = append(out, [2]string{parts[0], parts[1]})
		}
	}
	return out
}

func worktreeCheckedOutBranches(ctx context.Context, dir string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(dir) == "" {
		return out
	}
	raw, err := runGit(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil || strings.TrimSpace(raw) == "" {
		return out
	}
	var curWT string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			curWT = ""
			continue
		}
		if strings.HasPrefix(line, "worktree ") {
			curWT = canonicalDirPath(strings.TrimPrefix(line, "worktree "))
		} else if strings.HasPrefix(line, "branch refs/heads/") && curWT != "" {
			br := strings.TrimPrefix(line, "branch refs/heads/")
			if br != "" {
				out[br] = curWT
			}
		}
	}
	return out
}

// syncRepoStates inspects each worktree after AI execution to capture all
// branches (including multi-branch runs and detached HEAD fallback), commits,
// and diff summaries created directly by AI steps.
func (ws *workspaceSet) syncRepoStates(ctx context.Context) (primaryBranch, primarySHA, combinedDiff string) {
	var diffParts []string
	for i := range ws.Repos {
		r := &ws.Repos[i]
		if strings.TrimSpace(r.WorkDir) == "" {
			continue
		}
		detected := make([]string, 0, 2)
		seen := map[string]bool{}
		addBranch := func(name string) {
			n := strings.TrimSpace(name)
			if n == "" || n == "HEAD" || seen[n] {
				return
			}
			seen[n] = true
			detected = append(detected, n)
		}

		curBr, bErr := runGit(ctx, r.WorkDir, "rev-parse", "--abbrev-ref", "HEAD")
		if bErr == nil && curBr != "" && curBr != "HEAD" {
			addBranch(curBr)
		}

		afterList := listLocalBranchesByDate(ctx, r.WorkDir)
		afterMap := make(map[string]string, len(afterList))
		for _, pair := range afterList {
			afterMap[pair[0]] = pair[1]
		}
		checkedOut := worktreeCheckedOutBranches(ctx, r.WorkDir)
		selfDir := canonicalDirPath(r.WorkDir)
		isOwnedByOtherWorktree := func(branch string) bool {
			wt, ok := checkedOut[branch]
			return ok && wt != "" && selfDir != "" && wt != selfDir
		}

		// Preserve previously detected branches from earlier rounds before pause/resume
		for _, prev := range r.WorkBranches {
			if _, ok := afterMap[prev]; ok && !isOwnedByOtherWorktree(prev) {
				addBranch(prev)
			}
		}

		// Detect all non-protected local branches created or advanced during this run
		if r.BaselineBranches != nil {
			baseClean := strings.TrimPrefix(strings.TrimSpace(r.BaseBranch), "origin/")
			for _, pair := range afterList {
				name, sha := pair[0], pair[1]
				if name == baseClean || IsProtectedBranch(name) || isOwnedByOtherWorktree(name) {
					continue
				}
				prevSHA, existed := r.BaselineBranches[name]
				if !existed || prevSHA != sha {
					addBranch(name)
				}
			}
		}

		curHEAD, hErr := runGit(ctx, r.WorkDir, "rev-parse", "HEAD")
		// Detached HEAD fallback (e.g. AI switched to detached HEAD after creating branches or reused worktree)
		if len(detected) == 0 && (bErr != nil || curBr == "" || curBr == "HEAD") && hErr == nil && curHEAD != "" && r.BaselineHEAD != "" && curHEAD != r.BaselineHEAD {
			baseClean := strings.TrimPrefix(strings.TrimSpace(r.BaseBranch), "origin/")
			merged := listLocalBranchesByDate(ctx, r.WorkDir, "--merged", "HEAD")
			for _, pair := range merged {
				name, sha := pair[0], pair[1]
				if name == baseClean || IsProtectedBranch(name) || sha == r.BaselineHEAD || isOwnedByOtherWorktree(name) {
					continue
				}
				if _, ancErr := runGit(ctx, r.WorkDir, "merge-base", "--is-ancestor", r.BaselineHEAD, sha); ancErr == nil {
					addBranch(name)
				}
			}
		}

		r.WorkBranches = detected
		r.BranchResults = nil
		if len(detected) > 0 {
			r.WorkBranch = detected[0]
			if primaryBranch == "" {
				primaryBranch = detected[0]
			}
			for _, br := range detected {
				brSHA := strings.TrimSpace(afterMap[br])
				brDiff := ""
				if brSHA != "" && r.BaselineHEAD != "" && brSHA != r.BaselineHEAD {
					baseForDiff := r.BaselineHEAD
					if mb, merr := runGit(ctx, r.WorkDir, "merge-base", r.BaselineHEAD, brSHA); merr == nil && strings.TrimSpace(mb) != "" {
						baseForDiff = strings.TrimSpace(mb)
					}
					if stat, serr := runGit(ctx, r.WorkDir, "diff", "--shortstat", baseForDiff+".."+brSHA); serr == nil && strings.TrimSpace(stat) != "" {
						brDiff = strings.TrimSpace(stat)
					}
				}
				r.BranchResults = append(r.BranchResults, domain.RunBranchResult{
					Branch:      br,
					CommitSHA:   brSHA,
					DiffSummary: brDiff,
				})
			}
		} else {
			r.WorkBranch = ""
		}

		targetSHA := ""
		if hErr == nil && curHEAD != "" && r.BaselineHEAD != "" && curHEAD != r.BaselineHEAD {
			targetSHA = curHEAD
		} else if len(r.BranchResults) > 0 && r.BaselineHEAD != "" {
			for _, brRes := range r.BranchResults {
				if brRes.CommitSHA != "" && brRes.CommitSHA != r.BaselineHEAD {
					targetSHA = brRes.CommitSHA
					break
				}
			}
		}
		if len(r.BranchResults) > 1 {
			var perBranchDiffs []string
			for _, brRes := range r.BranchResults {
				if brRes.DiffSummary != "" {
					perBranchDiffs = append(perBranchDiffs, fmt.Sprintf("%s: %s", brRes.Branch, brRes.DiffSummary))
				}
			}
			if len(perBranchDiffs) > 0 {
				r.DiffSummary = strings.Join(perBranchDiffs, "; ")
			}
		}
		if targetSHA != "" {
			r.CommitSHA = targetSHA
			if primarySHA == "" {
				primarySHA = targetSHA
			}
			if r.DiffSummary == "" {
				if stat, serr := runGit(ctx, r.WorkDir, "diff", "--shortstat", r.BaselineHEAD+".."+targetSHA); serr == nil && strings.TrimSpace(stat) != "" {
					r.DiffSummary = strings.TrimSpace(stat)
				}
			}
		}
		if strings.TrimSpace(r.DiffSummary) != "" {
			if ws.IsMulti {
				diffParts = append(diffParts, fmt.Sprintf("%s: %s", r.RepoName, strings.TrimSpace(r.DiffSummary)))
			} else {
				diffParts = append(diffParts, strings.TrimSpace(r.DiffSummary))
			}
		}
	}
	return primaryBranch, primarySHA, strings.Join(diffParts, "; ")
}

func (ws *workspaceSet) evaluateScopeGuard(ctx context.Context, c domain.RunContract) (ok bool, summary string, diffFiles, diffLines int, diffBody string) {
	if len(ws.Repos) == 0 {
		if c.WorkspaceMode == "readonly" {
			return true, "无绑定本地仓库（只读模式通过）", 0, 0, ""
		}
		return false, "缺少工作目录", 0, 0, ""
	}
	if !ws.IsMulti {
		return evaluateScopeGuard(ctx, ws.Repos[0].WorkDir, c, ws.Repos[0].BaselineStatus)
	}

	var totalFiles, totalLines int
	var diffParts []string
	var repoSummaries []string

	for i := range ws.Repos {
		r := &ws.Repos[i]
		curStatus, err := runGit(ctx, r.WorkDir, "status", "--porcelain")
		if err != nil {
			return false, fmt.Sprintf("读取仓库 %s git status 失败: %v", r.RepoName, err), totalFiles, totalLines, strings.Join(diffParts, "\n")
		}
		if c.WorkspaceMode == "readonly" {
			if strings.TrimSpace(curStatus) != strings.TrimSpace(r.BaselineStatus) {
				return false, fmt.Sprintf("只读工作流严禁修改仓库文件，检测到仓库 %s 存在未授权变更", r.RepoName), len(parseChangedFiles(curStatus)), 0, curStatus
			}
			continue
		}

		changed := parseChangedFiles(curStatus)
		rFiles := len(changed)
		rLines := 0
		numstat, _ := runGit(ctx, r.WorkDir, "diff", "--numstat")
		for _, line := range strings.Split(numstat, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if a, err := strconv.Atoi(fields[0]); err == nil {
					rLines += a
				}
				if d, err := strconv.Atoi(fields[1]); err == nil {
					rLines += d
				}
			}
		}
		for _, line := range strings.Split(curStatus, "\n") {
			if strings.HasPrefix(line, "?? ") {
				rel := strings.TrimSpace(strings.TrimPrefix(line, "?? "))
				if raw, err := os.ReadFile(filepath.Join(r.WorkDir, rel)); err == nil {
					rLines += bytes.Count(raw, []byte("\n")) + 1
				}
			}
		}

		totalFiles += rFiles
		totalLines += rLines
		if rFiles > 0 {
			r.DiffSummary = fmt.Sprintf("%d 文件 / %d 行", rFiles, rLines)
			repoSummaries = append(repoSummaries, fmt.Sprintf("%s(%d文件/%d行)", r.RepoName, rFiles, rLines))
			statOut, _ := runGit(ctx, r.WorkDir, "diff", "--stat")
			fullDiff, _ := runGit(ctx, r.WorkDir, "diff")
			part := fmt.Sprintf("=== 仓库：%s ===\n%s", r.RepoName, statOut)
			if fullDiff != "" {
				part += "\n\n" + truncateText(fullDiff, 5000)
			}
			diffParts = append(diffParts, part)
		}

		// Forbidden & Allowed path checks (match both relPath and repoName/relPath)
		for _, f := range changed {
			prefixed := r.RepoName + "/" + f
			for _, pat := range c.ForbiddenPaths {
				if matchPathRule(f, pat) || matchPathRule(prefixed, pat) {
					return false, fmt.Sprintf("仓库 %s 文件 %q 命中禁止路径规则 %q", r.RepoName, f, pat), totalFiles, totalLines, strings.Join(diffParts, "\n\n")
				}
			}
		}
		if len(c.AllowedPaths) > 0 {
			for _, f := range changed {
				prefixed := r.RepoName + "/" + f
				matched := false
				for _, pat := range c.AllowedPaths {
					if matchPathRule(f, pat) || matchPathRule(prefixed, pat) {
						matched = true
						break
					}
				}
				if !matched {
					return false, fmt.Sprintf("仓库 %s 文件 %q 不在允许修改白名单 [%s] 内", r.RepoName, f, strings.Join(c.AllowedPaths, ", ")), totalFiles, totalLines, strings.Join(diffParts, "\n\n")
				}
			}
		}
	}

	if c.WorkspaceMode == "readonly" {
		return true, fmt.Sprintf("只读校验通过（全部 %d 个仓库零文件改动）", len(ws.Repos)), 0, 0, ""
	}
	fullBody := strings.Join(diffParts, "\n\n")
	if c.MaxDiffFiles > 0 && totalFiles > c.MaxDiffFiles {
		return false, fmt.Sprintf("多仓累计改动文件数 %d 超过上限 %d", totalFiles, c.MaxDiffFiles), totalFiles, totalLines, fullBody
	}
	if c.MaxDiffLines > 0 && totalLines > c.MaxDiffLines {
		return false, fmt.Sprintf("多仓累计改动行数 %d 超过上限 %d", totalLines, c.MaxDiffLines), totalFiles, totalLines, fullBody
	}
	if len(repoSummaries) == 0 {
		return true, "范围守卫通过（多仓均无文件改动）", 0, 0, ""
	}
	return true, fmt.Sprintf("范围守卫通过（总计 %d 文件 / %d 行：%s）", totalFiles, totalLines, strings.Join(repoSummaries, "；")), totalFiles, totalLines, fullBody
}

func (ws *workspaceSet) deliverChanges(ctx context.Context, templateID, goal, policy string, reviewPassed bool, reviewMD string) (primarySHA string, deliverLog string, err error) {
	var logBuf strings.Builder
	var shas []string
	for i := range ws.Repos {
		r := &ws.Repos[i]
		statusOut, _ := runGit(ctx, r.WorkDir, "status", "--porcelain")
		hasUncommitted := strings.TrimSpace(statusOut) != ""
		curHEAD, _ := runGit(ctx, r.WorkDir, "rev-parse", "HEAD")
		hasNewCommit := r.BaselineHEAD != "" && curHEAD != "" && curHEAD != r.BaselineHEAD

		if !hasUncommitted && !hasNewCommit {
			if ws.IsMulti {
				logBuf.WriteString(fmt.Sprintf("- [%s] 无代码改动，未创建分支\n", r.RepoName))
			} else {
				logBuf.WriteString("工作区无新增文件改动，跳过提交\n")
			}
			continue
		}

		// Determine branch: keep AI-created non-protected branch, or lazily create fallback branch on detached HEAD
		curBr, _ := runGit(ctx, r.WorkDir, "rev-parse", "--abbrev-ref", "HEAD")
		if curBr == "" || curBr == "HEAD" {
			fallback := strings.TrimSpace(ws.FallbackBranch)
			if fallback == "" {
				fallback = "ai/run"
			}
			if IsProtectedBranch(fallback) {
				return "", logBuf.String(), fmt.Errorf("安全红线拦截：拒绝向仓库 %s 的受保护分支 %q 提交", r.RepoName, fallback)
			}
			if _, cerr := runGit(ctx, r.WorkDir, "checkout", "-B", fallback); cerr != nil {
				return "", logBuf.String(), fmt.Errorf("仓库 %s 创建隔离分支 %s 失败: %w", r.RepoName, fallback, cerr)
			}
			r.WorkBranch = fallback
		} else {
			if IsProtectedBranch(curBr) {
				return "", logBuf.String(), fmt.Errorf("安全红线拦截：拒绝向仓库 %s 的受保护分支 %q 提交", r.RepoName, curBr)
			}
			r.WorkBranch = curBr
		}

		if hasUncommitted {
			if _, gerr := runGit(ctx, r.WorkDir, "add", "-A"); gerr != nil {
				return "", logBuf.String(), fmt.Errorf("仓库 %s git add 失败: %w", r.RepoName, gerr)
			}
			commitMsg := fmt.Sprintf("ai(%s): %s", templateID, truncateLine(goal, 72))
			commitArgs := []string{}
			if name, err := runGit(ctx, r.WorkDir, "config", "user.name"); err != nil || strings.TrimSpace(name) == "" {
				commitArgs = append(commitArgs, "-c", "user.name=Lagrangian Runner")
			}
			if email, err := runGit(ctx, r.WorkDir, "config", "user.email"); err != nil || strings.TrimSpace(email) == "" {
				commitArgs = append(commitArgs, "-c", "user.email=runner@lagrangian.local")
			}
			commitArgs = append(commitArgs, "commit", "-m", commitMsg)
			if _, gerr := runGit(ctx, r.WorkDir, commitArgs...); gerr != nil {
				return "", logBuf.String(), fmt.Errorf("仓库 %s git commit 失败: %w", r.RepoName, gerr)
			}
		}
		sha, _ := runGit(ctx, r.WorkDir, "rev-parse", "HEAD")
		r.CommitSHA = strings.TrimSpace(sha)
		shas = append(shas, r.CommitSHA)
		if ws.IsMulti {
			logBuf.WriteString(fmt.Sprintf("- [%s] 已提交至分支 %s (%s)\n", r.RepoName, r.WorkBranch, r.CommitSHA))
		} else {
			logBuf.WriteString(fmt.Sprintf("已提交至分支 %s (%s)\n", r.WorkBranch, r.CommitSHA))
		}

		if (policy == "auto_push_branch" || policy == "auto_create_draft_mr") && r.CommitSHA != "" && (reviewPassed || reviewMD == "") {
			if IsProtectedBranch(r.WorkBranch) {
				return "", logBuf.String(), fmt.Errorf("安全红线拦截：禁止推送受保护分支 %q", r.WorkBranch)
			}
			pushOut, perr := runGit(ctx, r.WorkDir, "push", "-u", "origin", r.WorkBranch)
			if perr != nil {
				return "", logBuf.String() + "\n" + pushOut, fmt.Errorf("仓库 %s 推送分支失败: %w", r.RepoName, perr)
			}
			if ws.IsMulti {
				logBuf.WriteString(fmt.Sprintf("- [%s] 已推送分支 origin/%s\n", r.RepoName, r.WorkBranch))
			} else {
				logBuf.WriteString("已推送分支 origin/" + r.WorkBranch + "\n")
			}
		}
	}
	if len(shas) > 0 {
		primarySHA = shas[0]
	}
	return primarySHA, strings.TrimSpace(logBuf.String()), nil
}

func (ws *workspaceSet) toRepoTargets() []domain.RunRepoTarget {
	if len(ws.Repos) == 0 {
		return nil
	}
	out := make([]domain.RunRepoTarget, 0, len(ws.Repos))
	for _, r := range ws.Repos {
		wt := ""
		if r.WorkDir != r.RepoPath {
			wt = r.WorkDir
		}
		out = append(out, domain.RunRepoTarget{
			RepoName:      r.RepoName,
			RepoPath:      r.RepoPath,
			BaseBranch:    r.BaseBranch,
			WorkBranch:    r.WorkBranch,
			WorkBranches:  append([]string(nil), r.WorkBranches...),
			BranchResults: append([]domain.RunBranchResult(nil), r.BranchResults...),
			WorktreePath:  wt,
			CommitSHA:     r.CommitSHA,
			DiffSummary:   r.DiffSummary,
		})
	}
	return out
}
