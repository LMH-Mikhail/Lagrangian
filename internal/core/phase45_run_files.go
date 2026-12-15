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
	"strconv"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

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

	// Ensure candidate is lexically within rootAbs or rootReal before resolving symlinks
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

// ResolveAutoRunFile safely resolves a file referenced in an AutoRun's report/output
// strictly within that run's Worktree directory, its repo worktrees, or its persistent
// run-artifacts archive directory (preserving screenshot viewing after worktree cleanup).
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

// archiveRunArtifacts copies screenshots/artifacts from a run's worktree into
// data/run-artifacts/<run_id>/ so visual verification images remain viewable
// even after CleanupRunWorktree removes the temporary worktree.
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
