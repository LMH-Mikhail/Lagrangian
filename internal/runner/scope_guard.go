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

// RemoveWorktree safely removes an isolated git worktree directory and prunes metadata.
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

// IsWithinTimeWindow checks whether now falls inside "HH:MM-HH:MM" (supports
// cross-midnight windows like "23:00-07:00"). Empty window always returns true.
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

func IsProtectedBranch(branch string) bool {
	b := strings.ToLower(strings.TrimSpace(branch))
	if b == "main" || b == "master" || b == "develop" || b == "prod" || b == "production" {
		return true
	}
	return strings.HasPrefix(b, "release/") || strings.HasPrefix(b, "hotfix/")
}

func evaluateScopeGuard(ctx context.Context, workDir string, c domain.RunContract, baselineStatus string) (ok bool, summary string, diffFiles, diffLines int, diffBody string) {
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

	changedFiles := parseChangedFiles(curStatus)
	diffFiles = len(changedFiles)

	numstat, _ := runGit(ctx, workDir, "diff", "--numstat")
	for _, line := range strings.Split(numstat, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if a, err := strconv.Atoi(fields[0]); err == nil {
				diffLines += a
			}
			if d, err := strconv.Atoi(fields[1]); err == nil {
				diffLines += d
			}
		}
	}
	// Include line count of untracked new files
	for _, line := range strings.Split(curStatus, "\n") {
		if strings.HasPrefix(line, "?? ") {
			rel := strings.TrimSpace(strings.TrimPrefix(line, "?? "))
			if raw, err := os.ReadFile(filepath.Join(workDir, rel)); err == nil {
				diffLines += bytes.Count(raw, []byte("\n")) + 1
			}
		}
	}

	diffBody, _ = runGit(ctx, workDir, "diff", "--stat")
	if fullDiff, err := runGit(ctx, workDir, "diff"); err == nil && fullDiff != "" {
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
