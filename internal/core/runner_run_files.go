// 文件职责：安全解析自主执行产出物与截图文件路径，并在 Worktree 清理前归档持久化产物。
// 关键不变量：所有路径访问均经过词法边界与 Symlink 解析双重校验，严格限制在当前运行的 Worktree 或归档目录内，
// 防止路径穿越读取宿主机任意文件。

package core

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// ResolvedRunFile 表示经安全沙箱校验后的运行产出文件或目录解析结果。
type ResolvedRunFile struct {
	AbsPath  string
	RelPath  string
	Filename string
	MimeType string
	IsImage  bool
	IsDir    bool
	Line     int
}

var (
	reTrailingLineAnchor = regexp.MustCompile(`^(.*?)(?:#L(\d+)(?:-L?\d+)?|:(\d+)(?::\d+)?)$`)
	reMarkdownLinkTarget = regexp.MustCompile(`!?\[[^\]]*\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
)

func isImageExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg", ".bmp", ".ico":
		return true
	default:
		return false
	}
}

func detectRunFileMime(filename string) (string, bool) {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".webp":
		return "image/webp", true
	case ".gif":
		return "image/gif", true
	case ".svg":
		return "image/svg+xml", true
	case ".bmp":
		return "image/bmp", true
	case ".ico":
		return "image/x-icon", true
	case ".pdf":
		return "application/pdf", false
	case ".html", ".htm":
		return "text/html; charset=utf-8", false
	case ".md", ".markdown", ".go", ".ts", ".tsx", ".js", ".jsx", ".vue", ".py", ".sh", ".bash", ".zsh",
		".json", ".yaml", ".yml", ".toml", ".sql", ".css", ".scss", ".less", ".xml", ".txt", ".log", ".diff", ".patch", ".env":
		return "text/plain; charset=utf-8", false
	}
	if m := mime.TypeByExtension(ext); m != "" {
		return m, strings.HasPrefix(strings.ToLower(m), "image/")
	}
	return "application/octet-stream", false
}

func stripRunPathLineSuffix(raw string) (string, int) {
	s := strings.TrimSpace(raw)
	if unesc, err := url.PathUnescape(s); err == nil && unesc != "" {
		s = unesc
	}
	s = strings.TrimPrefix(s, "file://")
	if m := reTrailingLineAnchor.FindStringSubmatch(s); len(m) == 4 && m[1] != "" {
		lineStr := m[2]
		if lineStr == "" {
			lineStr = m[3]
		}
		if n, err := strconv.Atoi(lineStr); err == nil && n > 0 {
			return m[1], n
		}
	}
	return s, 0
}

func resolveWithinSafeRoot(rootDir, candidate string) (absFile string, relPath string, ok bool) {
	abs, rel, isDir, found := resolveWithinSafeRootEx(rootDir, candidate)
	if !found || isDir {
		return "", "", false
	}
	return abs, rel, true
}

// resolveWithinSafeRootEx 在 rootDir 沙箱内校验并解析候选路径：
// 先校验词法相对路径，再对 root 与目标同时执行 EvalSymlinks 二次校验，防止软链接逃逸越界读取。
func resolveWithinSafeRootEx(rootDir, candidate string) (absPath string, relPath string, isDir bool, ok bool) {
	rootDir = strings.TrimSpace(rootDir)
	if rootDir == "" {
		return "", "", false, false
	}
	rootAbs, err := filepath.Abs(rootDir)
	if err != nil {
		return "", "", false, false
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return "", "", false, false
	}
	info, err := os.Stat(rootReal)
	if err != nil || !info.IsDir() {
		return "", "", false, false
	}

	var target string
	if filepath.IsAbs(candidate) {
		target = filepath.Clean(candidate)
	} else {
		target = filepath.Join(rootAbs, filepath.Clean(candidate))
	}

	// 先在解析 Symlink 之前做词法边界校验，快速拦截含 ".." 的越界路径。
	rel, err := filepath.Rel(rootAbs, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		rel2, err2 := filepath.Rel(rootReal, target)
		if err2 != nil || rel2 == "." || rel2 == ".." || strings.HasPrefix(rel2, ".."+string(filepath.Separator)) {
			return "", "", false, false
		}
		rel = rel2
	}

	targetReal, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", "", false, false
	}
	realRel, err := filepath.Rel(rootReal, targetReal)
	if err != nil || realRel == "." || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) {
		return "", "", false, false
	}
	finfo, err := os.Stat(targetReal)
	if err != nil {
		return "", "", false, false
	}
	return targetReal, filepath.ToSlash(realRel), finfo.IsDir(), true
}

func (s *Service) runArchiveDir(dataDir, runID string) string {
	return filepath.Join(dataDir, "run-artifacts", strings.TrimSpace(runID))
}

// ResolveAutoRunFile 安全解析自主执行报告或日志中引用的文件路径（支持去除 #L 行号锚点）。
// 优先在当前运行的活跃 Worktree 根目录下查找，若现场已清理则回退至 data/run-artifacts/<run_id>/ 持久化归档目录。
func (s *Service) ResolveAutoRunFile(ctx context.Context, runID, rawPath string) (ResolvedRunFile, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return ResolvedRunFile{}, err
	}
	detail, err := store.GetAutoRunDetail(ctx, strings.TrimSpace(runID))
	if err != nil {
		return ResolvedRunFile{}, err
	}
	cleanReq, lineNum := stripRunPathLineSuffix(rawPath)
	if strings.TrimSpace(cleanReq) == "" {
		return ResolvedRunFile{}, fmt.Errorf("%w: 文件路径不能为空", ErrValidation)
	}

	roots := make([]string, 0, len(detail.Run.Contract.Repos)+2)
	if detail.Run.WorktreePath != "" {
		roots = append(roots, detail.Run.WorktreePath)
	}
	for _, rt := range detail.Run.Contract.Repos {
		if rt.WorktreePath != "" {
			roots = append(roots, rt.WorktreePath)
		}
	}
	archiveDir := s.runArchiveDir(cfg.Storage.DataDir, detail.Run.ID)

	// 1. Direct resolution inside active worktree roots
	for _, root := range roots {
		if absFile, rel, isDir, ok := resolveWithinSafeRootEx(root, cleanReq); ok {
			fn := filepath.Base(absFile)
			if isDir {
				return ResolvedRunFile{
					AbsPath:  absFile,
					RelPath:  rel,
					Filename: fn,
					MimeType: "inode/directory",
					IsDir:    true,
				}, nil
			}
			mt, isImg := detectRunFileMime(fn)
			return ResolvedRunFile{
				AbsPath:  absFile,
				RelPath:  rel,
				Filename: fn,
				MimeType: mt,
				IsImage:  isImg,
				Line:     lineNum,
			}, nil
		}
	}

	// 2. Archive fallback (works even after CleanupRunWorktree removed the worktree)
	var archiveCandidates []string
	if filepath.IsAbs(cleanReq) {
		// 支持直接指向 data/run-artifacts/<run_id>/...（含嵌套子目录）的绝对路径或 file:// 链接
		archiveCandidates = append(archiveCandidates, cleanReq)
		for _, root := range roots {
			if rootAbs, rerr := filepath.Abs(root); rerr == nil {
				if rel, rerr := filepath.Rel(rootAbs, filepath.Clean(cleanReq)); rerr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					archiveCandidates = append(archiveCandidates, rel)
				}
			}
		}
		// Fallback by basename inside artifacts/ or root of archiveDir
		base := filepath.Base(cleanReq)
		if base != "" && base != "." && base != "/" {
			archiveCandidates = append(archiveCandidates, filepath.Join("artifacts", base), base)
		}
	} else {
		archiveCandidates = append(archiveCandidates, cleanReq)
		base := filepath.Base(cleanReq)
		if base != "" && base != "." && base != cleanReq {
			archiveCandidates = append(archiveCandidates, filepath.Join("artifacts", base), base)
		}
	}

	for _, cand := range archiveCandidates {
		if absFile, rel, isDir, ok := resolveWithinSafeRootEx(archiveDir, cand); ok {
			fn := filepath.Base(absFile)
			if isDir {
				return ResolvedRunFile{
					AbsPath:  absFile,
					RelPath:  rel,
					Filename: fn,
					MimeType: "inode/directory",
					IsDir:    true,
				}, nil
			}
			mt, isImg := detectRunFileMime(fn)
			return ResolvedRunFile{
				AbsPath:  absFile,
				RelPath:  rel,
				Filename: fn,
				MimeType: mt,
				IsImage:  isImg,
				Line:     lineNum,
			}, nil
		}
	}

	if detail.Run.WorktreeCleaned {
		return ResolvedRunFile{}, fmt.Errorf("%w: 文件不存在（Worktree 现场已清理，且该文件未归档）", storage.ErrNotFound)
	}
	return ResolvedRunFile{}, fmt.Errorf("%w: 文件不存在或超出当前运行工作区范围", storage.ErrNotFound)
}

// archiveRunArtifacts 将运行产生的 artifacts/ 目录文件及报告引用的截图拷贝至持久化归档目录，
// 确保 CleanupRunWorktree 删除临时 Worktree 后仍可回看验收截图与产物（受单文件 20MiB 与总数 50 个上限保护）。
func (s *Service) archiveRunArtifacts(dataDir string, run domain.AutoRun) {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(run.ID) == "" || strings.TrimSpace(run.WorktreePath) == "" {
		return
	}
	rootAbs, err := filepath.Abs(run.WorktreePath)
	if err != nil {
		return
	}
	if _, err := os.Stat(rootAbs); err != nil {
		return
	}
	archiveDir := s.runArchiveDir(dataDir, run.ID)

	const (
		maxArchivedFiles = 50
		maxFileBytes     = 20 << 20 // 20 MiB per file
	)
	copied := 0
	seen := map[string]bool{}

	copyOne := func(srcAbs, rel string) {
		if copied >= maxArchivedFiles {
			return
		}
		rel = filepath.Clean(rel)
		if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || seen[rel] {
			return
		}
		info, err := os.Stat(srcAbs)
		if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > maxFileBytes {
			return
		}
		dst := filepath.Join(archiveDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return
		}
		in, err := os.Open(srcAbs)
		if err != nil {
			return
		}
		defer in.Close()
		out, err := os.Create(dst)
		if err != nil {
			return
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			_ = os.Remove(dst)
			return
		}
		_ = out.Close()
		seen[rel] = true
		copied++
	}

	// 1. Copy everything image/pdf/log/md inside <WorktreePath>/artifacts/
	artifactsDir := filepath.Join(rootAbs, "artifacts")
	if info, err := os.Stat(artifactsDir); err == nil && info.IsDir() {
		_ = filepath.WalkDir(artifactsDir, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			if copied >= maxArchivedFiles {
				return filepath.SkipAll
			}
			if rel, rerr := filepath.Rel(rootAbs, p); rerr == nil {
				copyOne(p, rel)
			}
			return nil
		})
	}

	// 2. Copy any image files explicitly referenced in OutputMD / ReviewMD that live inside worktree
	combinedMD := run.OutputMD + "\n" + run.ReviewMD
	for _, m := range reMarkdownLinkTarget.FindAllStringSubmatch(combinedMD, -1) {
		if len(m) < 2 {
			continue
		}
		cleanPath, _ := stripRunPathLineSuffix(m[1])
		if !isImageExt(filepath.Ext(cleanPath)) {
			continue
		}
		if absFile, rel, ok := resolveWithinSafeRoot(rootAbs, cleanPath); ok {
			copyOne(absFile, rel)
		}
	}
}

// detectSyntheticArtifactScreenshots 扫描运行工作区产物目录（artifacts/ 与顶层目录），
// 识别与本地自生成 .html/.htm/.svg 文件同目录同主名的截图图片（如 xxx_verify.html + xxx_verify.png），
// 用于在 L1 收尾阶段拦截以自绘 HTML 冒充真实页面截图的伪造验收证据。
func detectSyntheticArtifactScreenshots(worktreePath string) []string {
	if strings.TrimSpace(worktreePath) == "" {
		return nil
	}
	rootAbs, err := filepath.Abs(worktreePath)
	if err != nil {
		return nil
	}
	scanDirs := []struct {
		dir       string
		recursive bool
	}{
		{dir: filepath.Join(rootAbs, "artifacts"), recursive: true},
		{dir: rootAbs, recursive: false},
	}

	// dir -> stem -> {hasSyntheticSrc, imgRelPaths}
	type stemFiles struct {
		srcRel  string
		imgRels []string
	}
	byKey := map[string]*stemFiles{}
	record := func(p string) {
		rel, rerr := filepath.Rel(rootAbs, p)
		if rerr != nil {
			return
		}
		ext := strings.ToLower(filepath.Ext(p))
		stem := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
		if stem == "" {
			return
		}
		key := filepath.Dir(rel) + "|" + strings.ToLower(stem)
		entry := byKey[key]
		if entry == nil {
			entry = &stemFiles{}
			byKey[key] = entry
		}
		switch ext {
		case ".html", ".htm", ".svg":
			if entry.srcRel == "" {
				entry.srcRel = filepath.ToSlash(rel)
			}
		case ".png", ".jpg", ".jpeg", ".webp":
			entry.imgRels = append(entry.imgRels, filepath.ToSlash(rel))
		}
	}

	for _, sd := range scanDirs {
		info, serr := os.Stat(sd.dir)
		if serr != nil || !info.IsDir() {
			continue
		}
		if sd.recursive {
			_ = filepath.WalkDir(sd.dir, func(p string, d os.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return nil
				}
				record(p)
				return nil
			})
		} else {
			entries, rerr := os.ReadDir(sd.dir)
			if rerr != nil {
				continue
			}
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				record(filepath.Join(sd.dir, e.Name()))
			}
		}
	}

	var suspects []string
	for _, entry := range byKey {
		if entry.srcRel != "" && len(entry.imgRels) > 0 {
			for _, img := range entry.imgRels {
				suspects = append(suspects, fmt.Sprintf("%s（存在同源本地文件 %s）", img, entry.srcRel))
			}
		}
	}
	sort.Strings(suspects)
	return suspects
}
