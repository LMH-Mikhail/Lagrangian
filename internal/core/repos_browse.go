package core

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

type RepoTreeEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"` // "dir" | "file"
	Size int64  `json:"size,omitempty"`
}

type RepoTreeResult struct {
	RepoID     string          `json:"repo_id"`
	RepoName   string          `json:"repo_name"`
	Ref        string          `json:"ref"`
	Path       string          `json:"path"`
	SourceMode string          `json:"source_mode"`
	Entries    []RepoTreeEntry `json:"entries"`
}

type RepoFileResult struct {
	RepoID     string `json:"repo_id"`
	RepoName   string `json:"repo_name"`
	Ref        string `json:"ref"`
	Path       string `json:"path"`
	Filename   string `json:"filename"`
	MimeType   string `json:"mime_type"`
	IsImage    bool   `json:"is_image"`
	IsBinary   bool   `json:"is_binary"`
	Content    string `json:"content,omitempty"`
	RawBytes   []byte `json:"-"`
	TotalLines int    `json:"total_lines"`
	Truncated  bool   `json:"truncated"`
	SizeBytes  int    `json:"size_bytes"`
}

func cleanBrowseRelPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "." || s == "/" {
		return "", nil
	}
	if strings.ContainsRune(s, '\x00') {
		return "", fmt.Errorf("%w: 非法文件路径", ErrValidation)
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("%w: 仅允许仓库内相对路径", ErrValidation)
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." || seg == ".git" {
			return "", fmt.Errorf("%w: 禁止越界或访问 .git 目录", ErrValidation)
		}
	}
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == "/" {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: 禁止路径穿越", ErrValidation)
	}
	return cleaned, nil
}

func sanitizeGitRefArg(ref string) (string, error) {
	r := strings.TrimSpace(ref)
	if r == "" {
		return "", nil
	}
	if strings.HasPrefix(r, "-") || strings.ContainsAny(r, "\x00\r\n ") {
		return "", fmt.Errorf("%w: 非法分支或引用名 %q", ErrValidation, ref)
	}
	return r, nil
}

func isLikelyBinaryBytes(buf []byte) bool {
	limit := len(buf)
	if limit > 8192 {
		limit = 8192
	}
	return bytes.IndexByte(buf[:limit], 0) >= 0
}

func sortRepoTreeEntries(entries []RepoTreeEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Type != entries[j].Type {
			return entries[i].Type == "dir"
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
}

func parseRemoteProjectSlug(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return ""
	}
	// Handle SSH form git@host:group/repo.git
	if strings.Contains(u, "@") && strings.Contains(u, ":") && !strings.Contains(u, "://") {
		idx := strings.Index(u, ":")
		slug := strings.Trim(strings.TrimSuffix(u[idx+1:], ".git"), "/")
		return slug
	}
	if parsed, err := url.Parse(u); err == nil && parsed.Path != "" {
		return strings.Trim(strings.TrimSuffix(parsed.Path, ".git"), "/")
	}
	return ""
}

func (s *Service) resolveRepoForBrowse(ctx context.Context, store *storage.Store, repoID string) (domain.WorkspaceRepo, *domain.IntegrationConnection, string, bool, error) {
	id := strings.TrimSpace(repoID)
	if id == "" {
		return domain.WorkspaceRepo{}, nil, "", false, fmt.Errorf("%w: 缺少 repo_id", ErrValidation)
	}
	repos, err := s.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})
	if err != nil {
		return domain.WorkspaceRepo{}, nil, "", false, err
	}
	var target *domain.WorkspaceRepo
	for i := range repos {
		if repos[i].ID == id {
			target = &repos[i]
			break
		}
	}
	if target == nil {
		return domain.WorkspaceRepo{}, nil, "", false, fmt.Errorf("%w: 未找到仓库 %s", storage.ErrNotFound, id)
	}
	wr := *target

	// 1. Remote host repository -> always use its CodeHost connection API
	if wr.SourceMode == "remote_host" || strings.HasPrefix(wr.WorkstationID, "remote:") {
		conn, err := s.getCodeHostConn(ctx, wr.ConnectionID)
		if err != nil {
			return wr, nil, "", false, err
		}
		proj := strings.TrimSpace(wr.RelPath)
		if proj == "" {
			proj = strings.TrimSpace(wr.RepoPath)
		}
		if proj == "" {
			proj = parseRemoteProjectSlug(wr.RemoteURL)
		}
		return wr, &conn, proj, false, nil
	}

	// 2. Local filesystem accessible on server host (server_local or same-host workstation)
	if wr.RepoPath != "" {
		if info, statErr := os.Stat(wr.RepoPath); statErr == nil && info.IsDir() {
			return wr, nil, "", true, nil
		}
	}

	// 3. Remote workstation repo whose disk isn't on server: try matching a configured remote_host connection
	if wr.ConnectionID != "" {
		if conn, err := s.getCodeHostConn(ctx, wr.ConnectionID); err == nil {
			proj := firstNonEmpty(parseRemoteProjectSlug(wr.RemoteURL), wr.RelPath)
			if proj != "" {
				return wr, &conn, proj, false, nil
			}
		}
	}
	if slug := parseRemoteProjectSlug(wr.RemoteURL); slug != "" {
		conns, _ := store.ListConnections(ctx, "code_host")
		lowURL := strings.ToLower(wr.RemoteURL)
		for i := range conns {
			c := conns[i]
			if !c.Enabled {
				continue
			}
			host := ""
			if parsed, perr := url.Parse(c.BaseURL); perr == nil {
				host = strings.ToLower(parsed.Hostname())
			}
			if host != "" && strings.Contains(lowURL, host) {
				return wr, &c, slug, false, nil
			}
		}
	}
	// Fallback: check if there is a sibling remote_host replica with the same repo name
	for _, other := range repos {
		if (other.SourceMode == "remote_host" || strings.HasPrefix(other.WorkstationID, "remote:")) &&
			strings.EqualFold(other.Name, wr.Name) && other.ConnectionID != "" {
			if conn, err := s.getCodeHostConn(ctx, other.ConnectionID); err == nil {
				proj := firstNonEmpty(other.RelPath, other.RepoPath)
				return wr, &conn, proj, false, nil
			}
		}
	}

	return wr, nil, "", false, fmt.Errorf("%w: 该仓库位于远端工作站且未关联可用的代码托管连接，服务端无法直接读取其目录", ErrValidation)
}

func (s *Service) ListRepoTree(ctx context.Context, repoID, ref, dirPath string) (RepoTreeResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return RepoTreeResult{}, err
	}
	cleanDir, err := cleanBrowseRelPath(dirPath)
	if err != nil {
		return RepoTreeResult{}, err
	}
	safeRef, err := sanitizeGitRefArg(ref)
	if err != nil {
		return RepoTreeResult{}, err
	}
	wr, conn, remoteProj, useLocal, err := s.resolveRepoForBrowse(ctx, store, repoID)
	if err != nil {
		return RepoTreeResult{}, err
	}
	effectiveRef := firstNonEmpty(safeRef, firstNonEmpty(wr.Branch, wr.DefaultBranch))

	var entries []RepoTreeEntry
	if useLocal {
		useWorktreeFS := safeRef == "" || (wr.Branch != "" && safeRef == wr.Branch)
		if useWorktreeFS {
			targetDir := wr.RepoPath
			if cleanDir != "" {
				targetDir = filepath.Join(wr.RepoPath, filepath.FromSlash(cleanDir))
			}
			rootAbs, _ := filepath.Abs(wr.RepoPath)
			dirAbs, _ := filepath.Abs(targetDir)
			if rel, rerr := filepath.Rel(rootAbs, dirAbs); rerr != nil || strings.HasPrefix(rel, "..") {
				return RepoTreeResult{}, fmt.Errorf("%w: 目录越界", ErrValidation)
			}
			dirItems, rerr := os.ReadDir(dirAbs)
			if rerr != nil {
				return RepoTreeResult{}, fmt.Errorf("%w: 读取目录失败: %v", storage.ErrNotFound, rerr)
			}
			for _, item := range dirItems {
				if item.Name() == ".git" {
					continue
				}
				typ := "file"
				var sz int64
				if item.IsDir() {
					typ = "dir"
				} else if fi, ferr := item.Info(); ferr == nil {
					sz = fi.Size()
				}
				relP := item.Name()
				if cleanDir != "" {
					relP = cleanDir + "/" + item.Name()
				}
				entries = append(entries, RepoTreeEntry{
					Name: item.Name(),
					Path: relP,
					Type: typ,
					Size: sz,
				})
			}
		} else {
			treeSpec := safeRef
			if cleanDir != "" {
				treeSpec = safeRef + ":" + cleanDir
			}
			cmd := exec.CommandContext(ctx, "git", "-C", wr.RepoPath, "ls-tree", "-l", treeSpec)
			out, gerr := cmd.Output()
			if gerr != nil {
				return RepoTreeResult{}, fmt.Errorf("%w: 无法读取分支 %s 的目录树", storage.ErrNotFound, safeRef)
			}
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if line == "" {
					continue
				}
				tabIdx := strings.IndexByte(line, '\t')
				if tabIdx <= 0 {
					continue
				}
				meta := strings.Fields(line[:tabIdx])
				name := line[tabIdx+1:]
				if len(meta) < 4 || name == "" {
					continue
				}
				typ := "file"
				if meta[1] == "tree" {
					typ = "dir"
				}
				sz, _ := strconv.ParseInt(meta[3], 10, 64)
				relP := name
				if cleanDir != "" {
					relP = cleanDir + "/" + name
				}
				entries = append(entries, RepoTreeEntry{
					Name: name,
					Path: relP,
					Type: typ,
					Size: sz,
				})
			}
		}
	} else if conn != nil {
		if conn.Driver == "github" {
			gh := s.buildGitHubClient(*conn)
			raw, gerr := gh.ListTree(ctx, remoteProj, effectiveRef, cleanDir)
			if gerr != nil {
				return RepoTreeResult{}, gerr
			}
			for _, it := range raw {
				entries = append(entries, RepoTreeEntry{Name: it.Name, Path: it.Path, Type: it.Type, Size: it.Size})
			}
		} else {
			gl, berr := s.buildGitLabClient(ctx, *conn)
			if berr != nil {
				return RepoTreeResult{}, berr
			}
			raw, gerr := gl.ListTree(ctx, remoteProj, effectiveRef, cleanDir)
			if gerr != nil {
				return RepoTreeResult{}, gerr
			}
			for _, it := range raw {
				entries = append(entries, RepoTreeEntry{Name: it.Name, Path: it.Path, Type: it.Type})
			}
		}
	}

	sortRepoTreeEntries(entries)
	return RepoTreeResult{
		RepoID:     wr.ID,
		RepoName:   wr.Name,
		Ref:        effectiveRef,
		Path:       cleanDir,
		SourceMode: wr.SourceMode,
		Entries:    entries,
	}, nil
}

func (s *Service) ReadRepoFile(ctx context.Context, repoID, ref, filePath string, maxBytes int64) (RepoFileResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return RepoFileResult{}, err
	}
	cleanFile, err := cleanBrowseRelPath(filePath)
	if err != nil || cleanFile == "" {
		if err != nil {
			return RepoFileResult{}, err
		}
		return RepoFileResult{}, fmt.Errorf("%w: 文件路径不能为空", ErrValidation)
	}
	safeRef, err := sanitizeGitRefArg(ref)
	if err != nil {
		return RepoFileResult{}, err
	}
	if maxBytes <= 0 {
		maxBytes = 256 * 1024
	}
	wr, conn, remoteProj, useLocal, err := s.resolveRepoForBrowse(ctx, store, repoID)
	if err != nil {
		return RepoFileResult{}, err
	}
	effectiveRef := firstNonEmpty(safeRef, firstNonEmpty(wr.Branch, wr.DefaultBranch))

	var buf []byte
	var truncated bool
	if useLocal {
		useWorktreeFS := safeRef == "" || (wr.Branch != "" && safeRef == wr.Branch)
		if useWorktreeFS {
			absFile, _, ok := resolveWithinSafeRoot(wr.RepoPath, cleanFile)
			if !ok {
				return RepoFileResult{}, fmt.Errorf("%w: 文件不存在或超出仓库范围", storage.ErrNotFound)
			}
			raw, rerr := os.ReadFile(absFile)
			if rerr != nil {
				return RepoFileResult{}, fmt.Errorf("%w: 读取文件失败: %v", storage.ErrNotFound, rerr)
			}
			if int64(len(raw)) > maxBytes {
				truncated = true
				buf = raw[:maxBytes]
			} else {
				buf = raw
			}
		} else {
			cmd := exec.CommandContext(ctx, "git", "-C", wr.RepoPath, "show", safeRef+":"+cleanFile)
			raw, gerr := cmd.Output()
			if gerr != nil {
				return RepoFileResult{}, fmt.Errorf("%w: 无法从分支 %s 读取文件 %s", storage.ErrNotFound, safeRef, cleanFile)
			}
			if int64(len(raw)) > maxBytes {
				truncated = true
				buf = raw[:maxBytes]
			} else {
				buf = raw
			}
		}
	} else if conn != nil {
		if conn.Driver == "github" {
			gh := s.buildGitHubClient(*conn)
			buf, truncated, err = gh.GetFileRaw(ctx, remoteProj, effectiveRef, cleanFile, maxBytes)
			if err != nil {
				return RepoFileResult{}, err
			}
		} else {
			gl, berr := s.buildGitLabClient(ctx, *conn)
			if berr != nil {
				return RepoFileResult{}, berr
			}
			buf, truncated, err = gl.GetFileRaw(ctx, remoteProj, effectiveRef, cleanFile, maxBytes)
			if err != nil {
				return RepoFileResult{}, err
			}
		}
	}

	fn := path.Base(cleanFile)
	mt, isImg := detectRunFileMime(fn)
	isBin := !isImg && isLikelyBinaryBytes(buf)
	res := RepoFileResult{
		RepoID:    wr.ID,
		RepoName:  wr.Name,
		Ref:       effectiveRef,
		Path:      cleanFile,
		Filename:  fn,
		MimeType:  mt,
		IsImage:   isImg,
		IsBinary:  isBin,
		RawBytes:  buf,
		Truncated: truncated,
		SizeBytes: len(buf),
	}
	if !isImg && !isBin {
		res.Content = string(buf)
		if res.Content != "" {
			res.TotalLines = strings.Count(res.Content, "\n") + 1
		}
	}
	return res, nil
}
