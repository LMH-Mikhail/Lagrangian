// scope_guard.go 实现执行引擎的核心安全守卫原语：
// 1. 受保护分支红线检测（IsProtectedBranch），拦截对主干与发布分支的自主修改或推送；
// 2. 只读零改动检查（readonly 模式比对执行前后 git status，发现未授权写入立即失败）；
// 3. 路径白名单（AllowedPaths）与黑名单（ForbiddenPaths）规则匹配及变更文件数/行数上限校验；
// 4. 隔离 Worktree 安全清理与运行时间窗口（支持跨午夜区间）校验。
package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// RemoveWorktree 强制移除隔离的 Git Worktree 目录并执行 `git worktree prune` 清理元数据，
// 若目录残留则进一步使用 os.RemoveAll 兜底删除。
func RemoveWorktree(ctx context.Context, repoPath, worktreePath string) error {
	wt := strings.TrimSpace(worktreePath)
	if wt == "" {
		return nil
	}
	if strings.TrimSpace(repoPath) != "" {
		_, _ = runGit(ctx, repoPath, "worktree", "remove", "--force", wt)
		_, _ = runGit(ctx, repoPath, "worktree", "prune")
	}
	if _, err := os.Stat(wt); err == nil {
		return os.RemoveAll(wt)
	}
	return nil
}

// IsWithinTimeWindow 判断时刻 now 是否处于 "HH:MM-HH:MM" 允许执行窗口内（支持跨午夜如 "23:00-07:00"）。
// 窗口为空或格式非法时默认放行（返回 true）。
func IsWithinTimeWindow(window string, now time.Time) bool {
	w := strings.TrimSpace(window)
	if w == "" {
		return true
	}
	parts := strings.Split(w, "-")
	if len(parts) != 2 {
		return true
	}
	startMin, ok1 := parseHHMM(parts[0])
	endMin, ok2 := parseHHMM(parts[1])
	if !ok1 || !ok2 {
		return true
	}
	cur := now.Hour()*60 + now.Minute()
	if startMin <= endMin {
		return cur >= startMin && cur <= endMin
	}
	// Cross-midnight window (e.g. 23:00-07:00)
	return cur >= startMin || cur <= endMin
}

func parseHHMM(s string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// IsProtectedBranch 判断目标分支名是否命中受保护分支红线（main/master/develop/prod/production
// 以及 release/*、hotfix/* 前缀）；命中时引擎严禁在该分支上自主检出修改、提交或推送。
func IsProtectedBranch(branch string) bool {
	b := strings.ToLower(strings.TrimSpace(branch))
	if b == "main" || b == "master" || b == "develop" || b == "prod" || b == "production" {
		return true
	}
	return strings.HasPrefix(b, "release/") || strings.HasPrefix(b, "hotfix/")
}

// collectWorkDirDiffStats 统计单个工作区相对 baselineHEAD 的全部变更（已提交 + 工作区未提交 + 未追踪新文件）；
// 当 baselineHEAD 为空时回退为仅统计当前工作区未提交变更。
func collectWorkDirDiffStats(ctx context.Context, workDir, baselineHEAD, curStatus string) (changedFiles []string, diffLines int, statOut, fullDiff string) {
	baseRef := strings.TrimSpace(baselineHEAD)
	seen := map[string]bool{}
	addFile := func(f string) {
		f = strings.TrimSpace(f)
		if f == "" || seen[f] {
			return
		}
		seen[f] = true
		changedFiles = append(changedFiles, f)
	}

	if baseRef != "" {
		if names, err := runGit(ctx, workDir, "diff", "--name-only", baseRef); err == nil {
			for _, line := range strings.Split(names, "\n") {
				addFile(line)
			}
		}
		if numstat, err := runGit(ctx, workDir, "diff", "--numstat", baseRef); err == nil {
			diffLines += parseNumstatLines(numstat)
		}
		statOut, _ = runGit(ctx, workDir, "diff", "--stat", baseRef)
		fullDiff, _ = runGit(ctx, workDir, "diff", baseRef)
	} else {
		for _, f := range parseChangedFiles(curStatus) {
			addFile(f)
		}
		if numstat, err := runGit(ctx, workDir, "diff", "--numstat"); err == nil {
			diffLines += parseNumstatLines(numstat)
		}
		statOut, _ = runGit(ctx, workDir, "diff", "--stat")
		fullDiff, _ = runGit(ctx, workDir, "diff")
	}

	// Include untracked new files (git diff <baseRef> does not include untracked files).
	for _, line := range strings.Split(curStatus, "\n") {
		if strings.HasPrefix(line, "?? ") {
			rel := strings.TrimSpace(strings.TrimPrefix(line, "?? "))
			if rel == "" {
				continue
			}
			addFile(rel)
			if raw, err := os.ReadFile(filepath.Join(workDir, rel)); err == nil {
				diffLines += bytes.Count(raw, []byte("\n")) + 1
			}
		}
	}
	return changedFiles, diffLines, statOut, fullDiff
}

func parseNumstatLines(numstat string) int {
	total := 0
	for _, line := range strings.Split(numstat, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if a, err := strconv.Atoi(fields[0]); err == nil {
				total += a
			}
			if d, err := strconv.Atoi(fields[1]); err == nil {
				total += d
			}
		}
	}
	return total
}

// evaluateScopeGuard 对单个工作目录执行范围守卫检查：
// - readonly 模式：严格要求 `git status --porcelain` 与执行前基线完全一致（零文件改动）；
// - worktree 模式：统计相对 baselineHEAD 的已提交/未提交变更与未追踪新文件行数，依次校验禁止路径黑名单、
//   允许路径白名单（非空时生效）以及最大改动文件数/行数阈值，任一越界即阻断交付。
func evaluateScopeGuard(ctx context.Context, workDir string, c domain.RunContract, baselineStatus, baselineHEAD string) (ok bool, summary string, diffFiles, diffLines int, diffBody string) {
	if strings.TrimSpace(workDir) == "" {
		if c.WorkspaceMode == "readonly" {
			return true, "无绑定本地仓库（只读模式通过）", 0, 0, ""
		}
		return false, "缺少工作目录", 0, 0, ""
	}
	curStatus, err := runGit(ctx, workDir, "status", "--porcelain")
	if err != nil {
		return false, "读取 git status 失败: " + err.Error(), 0, 0, ""
	}
	if c.WorkspaceMode == "readonly" {
		if strings.TrimSpace(curStatus) != strings.TrimSpace(baselineStatus) {
			return false, "只读工作流严禁修改仓库文件，检测到未授权文件变更", len(parseChangedFiles(curStatus)), 0, curStatus
		}
		return true, "只读校验通过（仓库零文件改动）", 0, 0, ""
	}

	changedFiles, diffLines, statOut, fullDiff := collectWorkDirDiffStats(ctx, workDir, baselineHEAD, curStatus)
	diffFiles = len(changedFiles)

	diffBody = statOut
	if fullDiff != "" {
		diffBody = diffBody + "\n\n" + truncateText(fullDiff, 8000)
	}

	// Check forbidden paths
	for _, f := range changedFiles {
		for _, pat := range c.ForbiddenPaths {
			if matchPathRule(f, pat) {
				return false, fmt.Sprintf("文件 %q 命中禁止路径规则 %q", f, pat), diffFiles, diffLines, diffBody
			}
		}
	}
	// Check allowed path whitelist when non-empty
	if len(c.AllowedPaths) > 0 {
		for _, f := range changedFiles {
			matched := false
			for _, pat := range c.AllowedPaths {
				if matchPathRule(f, pat) {
					matched = true
					break
				}
			}
			if !matched {
				return false, fmt.Sprintf("文件 %q 不在允许修改白名单 [%s] 内", f, strings.Join(c.AllowedPaths, ", ")), diffFiles, diffLines, diffBody
			}
		}
	}
	if c.MaxDiffFiles > 0 && diffFiles > c.MaxDiffFiles {
		return false, fmt.Sprintf("改动文件数 %d 超过上限 %d", diffFiles, c.MaxDiffFiles), diffFiles, diffLines, diffBody
	}
	if c.MaxDiffLines > 0 && diffLines > c.MaxDiffLines {
		return false, fmt.Sprintf("改动行数 %d 超过上限 %d", diffLines, c.MaxDiffLines), diffFiles, diffLines, diffBody
	}
	return true, fmt.Sprintf("范围守卫通过（改动 %d 文件 / %d 行）", diffFiles, diffLines), diffFiles, diffLines, diffBody
}

// matchPathRule 统一使用 POSIX 斜杠规范化后匹配路径规则，依次支持 `dir/**` 递归前缀、
// 完整路径 glob、文件名 glob 及普通前缀匹配。
func matchPathRule(filePath, pattern string) bool {
	fp := filepath.ToSlash(strings.TrimSpace(filePath))
	pat := filepath.ToSlash(strings.TrimSpace(pattern))
	if pat == "" {
		return false
	}
	if strings.HasSuffix(pat, "/**") {
		prefix := strings.TrimSuffix(pat, "/**")
		return fp == prefix || strings.HasPrefix(fp, prefix+"/")
	}
	if ok, _ := path.Match(pat, fp); ok {
		return true
	}
	if ok, _ := path.Match(pat, path.Base(fp)); ok {
		return true
	}
	return strings.HasPrefix(fp, pat)
}

func parseChangedFiles(porcelain string) []string {
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(porcelain, "\n") {
		if len(line) < 4 {
			continue
		}
		rel := strings.TrimSpace(line[3:])
		if idx := strings.Index(rel, " -> "); idx >= 0 {
			rel = strings.TrimSpace(rel[idx+4:])
		}
		rel = strings.Trim(rel, `"`)
		if rel != "" && !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	return out
}
