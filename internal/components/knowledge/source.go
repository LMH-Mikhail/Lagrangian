// Package knowledge 实现通用本地目录与远端 Git 知识库的同步、安全读写、可写远端仓库自动
// commit/rebase/push 以及 Markdown 标题提取与索引构建。
//
// 安全与并发约束：
//   - 凭据保护：所有远端 Git 操作通过 GIT_TERMINAL_PROMPT=0 与临时 0700 权限 GIT_ASKPASS 脚本注入令牌，
//     命令结束后立即删除临时脚本，严禁将密码或 Token 写入 .git/config 或命令行参数；
//   - 路径沙箱：所有读写/删除均通过 safeJoin 阻止相对路径穿越（..）与根目录越界，且仅放行 .md/.markdown/.txt/.html/.htm；
//   - 并发串行化：按 kbID 维护进程内互斥锁（lockKB），防止同一镜像仓库并发写文件或执行 Git 变基造成工作区损坏；
//   - 安全写回：可写 remote_git 采用 fetch -> commit -> rebase（有远端领先时）-> push（绝不 force-push），
//     任何冲突或推送失败都会自动 abort rebase 并 reset --hard 回滚至操作前 preSHA，保持镜像洁净。
package knowledge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	stdhtml "html"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

var (
	kbLocksMu sync.Mutex
	kbLocks   = map[string]*sync.Mutex{}
)

func lockKB(kbID string) func() {
	kbLocksMu.Lock()
	mu, ok := kbLocks[kbID]
	if !ok {
		mu = &sync.Mutex{}
		kbLocks[kbID] = mu
	}
	kbLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

var allowedExts = map[string]bool{
	".md":       true,
	".markdown": true,
	".txt":      true,
	".html":     true,
	".htm":      true,
}

var (
	htmlCommentRe     = regexp.MustCompile(`(?s)<!--.*?-->`)
	htmlStripBlockRes = []*regexp.Regexp{
		regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script>`),
		regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style>`),
		regexp.MustCompile(`(?is)<noscript\b[^>]*>.*?</noscript>`),
		regexp.MustCompile(`(?is)<template\b[^>]*>.*?</template>`),
	}
	htmlTitleTagRe    = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title>`)
	htmlH1TagRe       = regexp.MustCompile(`(?is)<h1\b[^>]*>(.*?)</h1>`)
	htmlBlockSepRe    = regexp.MustCompile(`(?i)</?(?:p|div|section|article|header|footer|main|aside|nav|tr|td|th|li|ul|ol|dt|dd|h[1-6]|br|hr|blockquote|pre|table|thead|tbody|tfoot)\b[^>]*>`)
	htmlAnyTagRe      = regexp.MustCompile(`<[^>]+>`)
	htmlMultiSpaceRe  = regexp.MustCompile(`[ \t\f\v]+`)
	htmlMultiNewlines = regexp.MustCompile(`\n{3,}`)
)

// IsHTMLPath 判断知识库文档路径是否为独立 HTML 文档（.html / .htm）。
func IsHTMLPath(relPath string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(relPath)))
	return ext == ".html" || ext == ".htm"
}

var skipDirs = map[string]bool{
	".git":         true,
	".obsidian":    true,
	"node_modules": true,
	"vendor":       true,
	".venv":        true,
	"dist":         true,
	"build":        true,
}

// RootDir 返回知识库当前生效的本地文件根目录：
// local_dir 直接使用用户配置的 Location，remote_git 与 wiki 使用平台托管的 MirrorDir。
func RootDir(kb domain.KnowledgeBase) string {
	if kb.SourceType == "remote_git" || kb.SourceType == "wiki" {
		return kb.MirrorDir
	}
	return kb.Location
}

// SyncRemoteGit 将远端 Git 知识库克隆或更新至 kb.MirrorDir（只读库使用 --depth 1 浅克隆以节省流量）。
// 认证凭据通过临时 GIT_ASKPASS 脚本传递，确保密钥绝不进入 .git/config。
func SyncRemoteGit(ctx context.Context, kb domain.KnowledgeBase, secret string) (string, error) {
	if kb.SourceType != "remote_git" {
		return "", nil
	}
	unlock := lockKB(kb.ID)
	defer unlock()
	return syncRemoteGitLocked(ctx, kb, secret)
}

func syncRemoteGitLocked(ctx context.Context, kb domain.KnowledgeBase, secret string) (string, error) {
	if strings.TrimSpace(kb.MirrorDir) == "" {
		return "", errors.New("知识库镜像目录未设置")
	}
	if err := os.MkdirAll(filepath.Dir(kb.MirrorDir), 0o755); err != nil {
		return "", err
	}

	env, cleanup, err := gitAuthEnv(secret)
	if err != nil {
		return "", err
	}
	defer cleanup()

	gitDir := filepath.Join(kb.MirrorDir, ".git")
	branch := strings.TrimSpace(kb.Branch)
	if _, err := os.Stat(gitDir); errors.Is(err, os.ErrNotExist) {
		args := []string{"clone"}
		if kb.ReadOnly {
			args = append(args, "--depth", "1")
		}
		if branch != "" {
			args = append(args, "--branch", branch)
		}
		args = append(args, kb.Location, kb.MirrorDir)
		if _, err := runGitEnv(ctx, env, args...); err != nil {
			return "", fmt.Errorf("克隆远端知识库失败: %w", err)
		}
	} else {
		fetchArgs := []string{"-C", kb.MirrorDir, "fetch", "origin"}
		if kb.ReadOnly {
			fetchArgs = []string{"-C", kb.MirrorDir, "fetch", "--depth", "1", "origin"}
		}
		if branch != "" {
			fetchArgs = append(fetchArgs, branch)
		}
		if _, err := runGitEnv(ctx, env, fetchArgs...); err != nil {
			return "", fmt.Errorf("拉取远端知识库失败: %w", err)
		}
		if branch != "" {
			if _, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "checkout", "-B", branch, "FETCH_HEAD"); err != nil {
				return "", fmt.Errorf("切换远端知识库分支 %s 失败: %w", branch, err)
			}
		} else {
			if _, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", "FETCH_HEAD"); err != nil {
				return "", fmt.Errorf("更新远端知识库工作区失败: %w", err)
			}
		}
	}

	sha, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(sha), nil
}

// RemotePushResult describes the outcome of saving and pushing a doc in a writable remote_git KB.
type RemotePushResult struct {
	Doc          storage.IndexedDoc
	CommitSHA    string
	PulledRemote bool
}

// WriteAndPushRemoteGit 在可写 remote_git 知识库中落盘文档变更、生成提交、
// 若远端分支领先则安全 rebase（冲突时自动 rebase --abort 并回滚至 preSHA），最后非强制推送回远端分支。
func WriteAndPushRemoteGit(
	ctx context.Context,
	kb domain.KnowledgeBase,
	relPath, content, secret, authorName, authorEmail string,
) (RemotePushResult, error) {
	if kb.SourceType != "remote_git" {
		return RemotePushResult{}, errors.New("仅适用于 remote_git 知识库")
	}
	if kb.ReadOnly {
		return RemotePushResult{}, errors.New("当前远端知识库为只读模式，不允许写入或推送")
	}

	unlock := lockKB(kb.ID)
	defer unlock()

	// Ensure mirror is initialized
	gitDir := filepath.Join(kb.MirrorDir, ".git")
	if _, err := os.Stat(gitDir); errors.Is(err, os.ErrNotExist) {
		if _, err := syncRemoteGitLocked(ctx, kb, secret); err != nil {
			return RemotePushResult{}, err
		}
	}

	env, cleanup, err := gitAuthEnv(secret)
	if err != nil {
		return RemotePushResult{}, err
	}
	defer cleanup()

	// 若镜像先前以只读模式执行过浅克隆，写入前先 unshallow 还原完整历史，确保后续 rebase/push 正常。
	if _, err := os.Stat(filepath.Join(gitDir, "shallow")); err == nil {
		_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "fetch", "--unshallow", "origin")
	}

	branch := strings.TrimSpace(kb.Branch)
	if branch == "" {
		if bOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
			b := strings.TrimSpace(bOut)
			if b != "" && b != "HEAD" {
				branch = b
			}
		}
	}
	if branch == "" {
		branch = "main"
	}

	preSHAOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-parse", "HEAD")
	if err != nil {
		return RemotePushResult{}, fmt.Errorf("读取镜像仓库 HEAD 失败: %w", err)
	}
	preSHA := strings.TrimSpace(preSHAOut)

	// Fetch latest remote branch state before committing & rebasing.
	remoteRef := "origin/" + branch
	if _, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "fetch", "origin", "+refs/heads/"+branch+":refs/remotes/origin/"+branch); err != nil {
		return RemotePushResult{}, fmt.Errorf("拉取远端分支 %s 失败: %w", branch, err)
	}

	// Write the edited file into the mirror worktree.
	indexed, err := WriteDoc(kb, relPath, content)
	if err != nil {
		return RemotePushResult{}, err
	}

	// Check whether file actually changed compared to HEAD.
	statusOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "status", "--porcelain", "--", indexed.Doc.RelPath)
	if err != nil {
		return RemotePushResult{}, fmt.Errorf("检查仓库变更状态失败: %w", err)
	}
	if strings.TrimSpace(statusOut) == "" {
		return RemotePushResult{Doc: indexed, CommitSHA: preSHA}, nil
	}

	if _, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "add", "--", indexed.Doc.RelPath); err != nil {
		_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", preSHA)
		return RemotePushResult{}, fmt.Errorf("暂存文档变更失败: %w", err)
	}

	name := strings.TrimSpace(authorName)
	if name == "" {
		name = "Lagrangian"
	}
	email := strings.TrimSpace(authorEmail)
	if email == "" {
		email = "lagrangian@local"
	}
	commitMsg := fmt.Sprintf("docs(kb): update %s", indexed.Doc.RelPath)
	if _, err := runGitEnv(ctx, env,
		"-C", kb.MirrorDir,
		"-c", "user.name="+name,
		"-c", "user.email="+email,
		"commit", "-m", commitMsg, "--", indexed.Doc.RelPath,
	); err != nil {
		_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", preSHA)
		return RemotePushResult{}, fmt.Errorf("提交文档变更失败: %w", err)
	}

	// Check if remote branch has commits ahead of our base.
	pulledRemote := false
	behindOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-list", "--count", preSHA+".."+remoteRef)
	if err == nil && strings.TrimSpace(behindOut) != "0" && strings.TrimSpace(behindOut) != "" {
		pulledRemote = true
		if _, rbErr := runGitEnv(ctx, env,
			"-C", kb.MirrorDir,
			"-c", "user.name="+name,
			"-c", "user.email="+email,
			"rebase", remoteRef,
		); rbErr != nil {
			_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "rebase", "--abort")
			_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", preSHA)
			return RemotePushResult{}, errors.New("远端仓库存在同一文件的内容冲突，已自动中止变基并回滚本地改动，请先点击「同步」获取远端最新版本后再编辑")
		}
	}

	// 严禁使用 --force：推送失败时回滚本地镜像至 preSHA，避免覆盖远端他人提交。
	if _, pushErr := runGitEnv(ctx, env, "-C", kb.MirrorDir, "push", "origin", "HEAD:refs/heads/"+branch); pushErr != nil {
		_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", preSHA)
		return RemotePushResult{}, fmt.Errorf("推送至远端仓库失败，已回滚本地镜像（请检查写入权限或先同步远端最新提交）: %w", pushErr)
	}

	newSHAOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-parse", "HEAD")
	if err != nil {
		return RemotePushResult{}, err
	}
	return RemotePushResult{
		Doc:          indexed,
		CommitSHA:    strings.TrimSpace(newSHAOut),
		PulledRemote: pulledRemote,
	}, nil
}

// DeleteAndPushRemoteGit 在可写 remote_git 知识库中删除指定文档并提交推送：
// 删除前优先尝试 --ff-only 快进同步远端最新提交，提交后若仍落后则尝试 rebase，失败均回滚至 preSHA。
func DeleteAndPushRemoteGit(
	ctx context.Context,
	kb domain.KnowledgeBase,
	relPath, secret, authorName, authorEmail string,
) (RemotePushResult, error) {
	if kb.SourceType != "remote_git" {
		return RemotePushResult{}, errors.New("仅适用于 remote_git 知识库")
	}
	if kb.ReadOnly {
		return RemotePushResult{}, errors.New("当前远端知识库为只读模式，不允许删除或推送")
	}

	unlock := lockKB(kb.ID)
	defer unlock()

	gitDir := filepath.Join(kb.MirrorDir, ".git")
	if _, err := os.Stat(gitDir); errors.Is(err, os.ErrNotExist) {
		if _, err := syncRemoteGitLocked(ctx, kb, secret); err != nil {
			return RemotePushResult{}, err
		}
	}

	env, cleanup, err := gitAuthEnv(secret)
	if err != nil {
		return RemotePushResult{}, err
	}
	defer cleanup()

	if _, err := os.Stat(filepath.Join(gitDir, "shallow")); err == nil {
		_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "fetch", "--unshallow", "origin")
	}

	branch := strings.TrimSpace(kb.Branch)
	if branch == "" {
		if bOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
			b := strings.TrimSpace(bOut)
			if b != "" && b != "HEAD" {
				branch = b
			}
		}
	}
	if branch == "" {
		branch = "main"
	}

	preSHAOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-parse", "HEAD")
	if err != nil {
		return RemotePushResult{}, fmt.Errorf("读取镜像仓库 HEAD 失败: %w", err)
	}
	preSHA := strings.TrimSpace(preSHAOut)

	remoteRef := "origin/" + branch
	if _, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "fetch", "origin", "+refs/heads/"+branch+":refs/remotes/origin/"+branch); err != nil {
		return RemotePushResult{}, fmt.Errorf("拉取远端分支 %s 失败: %w", branch, err)
	}

	pulledRemote := false
	baseSHA := preSHA
	behindOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-list", "--count", preSHA+".."+remoteRef)
	if err == nil && strings.TrimSpace(behindOut) != "0" && strings.TrimSpace(behindOut) != "" {
		if _, ffErr := runGitEnv(ctx, env, "-C", kb.MirrorDir, "merge", "--ff-only", remoteRef); ffErr == nil {
			pulledRemote = true
			if curOut, shaErr := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-parse", "HEAD"); shaErr == nil {
				baseSHA = strings.TrimSpace(curOut)
			}
		}
	}

	cleanRel, err := DeleteDoc(kb, relPath)
	if err != nil {
		if pulledRemote {
			_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", preSHA)
		}
		return RemotePushResult{}, err
	}

	statusOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "status", "--porcelain", "--", cleanRel)
	if err != nil {
		_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", preSHA)
		return RemotePushResult{}, fmt.Errorf("检查仓库变更状态失败: %w", err)
	}
	if strings.TrimSpace(statusOut) == "" {
		return RemotePushResult{
			Doc:          storage.IndexedDoc{Doc: domain.KnowledgeDoc{KBID: kb.ID, RelPath: cleanRel}},
			CommitSHA:    baseSHA,
			PulledRemote: pulledRemote,
		}, nil
	}

	if _, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "add", "-A", "--", cleanRel); err != nil {
		_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", preSHA)
		return RemotePushResult{}, fmt.Errorf("暂存文档删除失败: %w", err)
	}

	name := strings.TrimSpace(authorName)
	if name == "" {
		name = "Lagrangian"
	}
	email := strings.TrimSpace(authorEmail)
	if email == "" {
		email = "lagrangian@local"
	}
	commitMsg := fmt.Sprintf("docs(kb): delete %s", cleanRel)
	if _, err := runGitEnv(ctx, env,
		"-C", kb.MirrorDir,
		"-c", "user.name="+name,
		"-c", "user.email="+email,
		"commit", "-m", commitMsg, "--", cleanRel,
	); err != nil {
		_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", preSHA)
		return RemotePushResult{}, fmt.Errorf("提交文档删除失败: %w", err)
	}

	behindAfterOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-list", "--count", baseSHA+".."+remoteRef)
	if err == nil && strings.TrimSpace(behindAfterOut) != "0" && strings.TrimSpace(behindAfterOut) != "" {
		pulledRemote = true
		if _, rbErr := runGitEnv(ctx, env,
			"-C", kb.MirrorDir,
			"-c", "user.name="+name,
			"-c", "user.email="+email,
			"rebase", remoteRef,
		); rbErr != nil {
			_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "rebase", "--abort")
			_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", preSHA)
			return RemotePushResult{}, errors.New("远端仓库存在同一文件的内容冲突，已自动中止变基并回滚本地改动，请先同步远端最新版本后再删除")
		}
	}

	if _, pushErr := runGitEnv(ctx, env, "-C", kb.MirrorDir, "push", "origin", "HEAD:refs/heads/"+branch); pushErr != nil {
		_, _ = runGitEnv(ctx, env, "-C", kb.MirrorDir, "reset", "--hard", preSHA)
		return RemotePushResult{}, fmt.Errorf("推送删除至远端仓库失败，已回滚本地镜像（请检查写入权限或先同步远端最新提交）: %w", pushErr)
	}

	newSHAOut, err := runGitEnv(ctx, env, "-C", kb.MirrorDir, "rev-parse", "HEAD")
	if err != nil {
		return RemotePushResult{}, err
	}
	return RemotePushResult{
		Doc:          storage.IndexedDoc{Doc: domain.KnowledgeDoc{KBID: kb.ID, RelPath: cleanRel}},
		CommitSHA:    strings.TrimSpace(newSHAOut),
		PulledRemote: pulledRemote,
	}, nil
}

// ScanDocs 遍历 rootDir 提取可索引的 Markdown/纯文本文档，自动跳过隐藏目录、构建产物目录与 >2MiB 大文件。
func ScanDocs(kbID, rootDir string) ([]storage.IndexedDoc, error) {
	info, err := os.Stat(rootDir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("知识库目录不可访问: %s", rootDir)
	}

	var docs []storage.IndexedDoc
	err = filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if p != rootDir && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if !allowedExts[ext] {
			return nil
		}
		rel, err := filepath.Rel(rootDir, p)
		if err != nil {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) > 2<<20 { // skip oversized >2MB text blobs
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		item := BuildIndexedDoc(kbID, relSlash, string(raw))
		if fi, statErr := d.Info(); statErr == nil {
			item.Doc.UpdatedAt = fi.ModTime().UTC()
		}
		docs = append(docs, item)
		return nil
	})
	return docs, err
}

// ReadDoc reads a single document safely inside rootDir.
func ReadDoc(kb domain.KnowledgeBase, relPath string) (domain.KnowledgeDocContent, error) {
	full, cleanRel, err := safeJoin(RootDir(kb), relPath)
	if err != nil {
		return domain.KnowledgeDocContent{}, err
	}
	raw, err := os.ReadFile(full)
	if err != nil {
		return domain.KnowledgeDocContent{}, err
	}
	indexed := BuildIndexedDoc(kb.ID, cleanRel, string(raw))
	if fi, err := os.Stat(full); err == nil {
		indexed.Doc.UpdatedAt = fi.ModTime().UTC()
	}
	return domain.KnowledgeDocContent{
		Doc:     indexed.Doc,
		Content: string(raw),
	}, nil
}

// WriteDoc writes a Markdown document inside any non-readonly knowledge base.
func WriteDoc(kb domain.KnowledgeBase, relPath, content string) (storage.IndexedDoc, error) {
	if kb.ReadOnly {
		return storage.IndexedDoc{}, errors.New("当前知识库为只读模式，不允许直接修改文件")
	}
	full, cleanRel, err := safeJoin(RootDir(kb), relPath)
	if err != nil {
		return storage.IndexedDoc{}, err
	}
	ext := strings.ToLower(filepath.Ext(cleanRel))
	if !allowedExts[ext] {
		return storage.IndexedDoc{}, errors.New("仅允许写入 .md / .markdown / .txt / .html / .htm 文档")
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return storage.IndexedDoc{}, err
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		return storage.IndexedDoc{}, err
	}
	return BuildIndexedDoc(kb.ID, cleanRel, content), nil
}

// DeleteDoc removes an existing Markdown/text document inside any non-readonly knowledge base.
func DeleteDoc(kb domain.KnowledgeBase, relPath string) (string, error) {
	if kb.ReadOnly {
		return "", errors.New("当前知识库为只读模式，不允许删除文件")
	}
	full, cleanRel, err := safeJoin(RootDir(kb), relPath)
	if err != nil {
		return "", err
	}
	ext := strings.ToLower(filepath.Ext(cleanRel))
	if !allowedExts[ext] {
		return "", errors.New("仅允许删除 .md / .markdown / .txt / .html / .htm 文档")
	}
	info, err := os.Stat(full)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", errors.New("目标路径为目录，不能作为文档删除")
	}
	if err := os.Remove(full); err != nil {
		return "", err
	}
	return cleanRel, nil
}

func BuildIndexedDoc(kbID, relPath, content string) storage.IndexedDoc {
	sum := sha256.Sum256([]byte(content))
	title := extractTitle(relPath, content)
	body := content
	if IsHTMLPath(relPath) {
		title = extractHTMLTitle(relPath, content)
		body = extractHTMLPlainText(content)
	}
	return storage.IndexedDoc{
		Doc: domain.KnowledgeDoc{
			ID:            uuid.NewString(),
			KBID:          kbID,
			RelPath:       relPath,
			Title:         title,
			ContentSHA256: hex.EncodeToString(sum[:]),
			SizeBytes:     int64(len(content)),
			UpdatedAt:     time.Now().UTC(),
		},
		Body: body,
	}
}

func stripHTMLHiddenBlocks(s string) string {
	for _, re := range htmlStripBlockRes {
		s = re.ReplaceAllString(s, " ")
	}
	return s
}

func extractHTMLTitle(relPath, content string) string {
	cleaned := stripHTMLHiddenBlocks(htmlCommentRe.ReplaceAllString(content, ""))
	for _, re := range []*regexp.Regexp{htmlTitleTagRe, htmlH1TagRe} {
		if m := re.FindStringSubmatch(cleaned); len(m) >= 2 {
			t := htmlAnyTagRe.ReplaceAllString(m[1], " ")
			t = strings.TrimSpace(htmlMultiSpaceRe.ReplaceAllString(stdhtml.UnescapeString(t), " "))
			if t != "" {
				return t
			}
		}
	}
	base := filepath.Base(relPath)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// extractHTMLPlainText 剥离脚本、样式、注释与标签，仅提取可见纯文本用于 FTS5 全文检索，
// 避免 HTML/CSS/JS 源码污染搜索结果或干扰图谱解析。
func extractHTMLPlainText(content string) string {
	s := stripHTMLHiddenBlocks(htmlCommentRe.ReplaceAllString(content, " "))
	s = htmlBlockSepRe.ReplaceAllString(s, "\n")
	s = htmlAnyTagRe.ReplaceAllString(s, " ")
	s = stdhtml.UnescapeString(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(htmlMultiSpaceRe.ReplaceAllString(line, " "))
		if line != "" {
			out = append(out, line)
		}
	}
	return htmlMultiNewlines.ReplaceAllString(strings.Join(out, "\n"), "\n\n")
}

func extractTitle(relPath, content string) string {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			t := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			if t != "" {
				return t
			}
		}
	}
	base := filepath.Base(relPath)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// safeJoin 校验并拼接相对路径，显式拒绝绝对路径、空路径与任何试图逃逸 rootDir 边界的 ".." 穿越。
func safeJoin(rootDir, relPath string) (string, string, error) {
	cleanRel := filepath.ToSlash(filepath.Clean(strings.TrimSpace(relPath)))
	if cleanRel == "" || cleanRel == "." || strings.HasPrefix(cleanRel, "/") || strings.HasPrefix(cleanRel, "..") || strings.Contains(cleanRel, "/../") {
		return "", "", errors.New("非法的文档相对路径")
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", "", err
	}
	full := filepath.Join(absRoot, filepath.FromSlash(cleanRel))
	relCheck, err := filepath.Rel(absRoot, full)
	if err != nil || strings.HasPrefix(relCheck, "..") {
		return "", "", errors.New("路径越界访问被拒绝")
	}
	return full, cleanRel, nil
}

// gitAuthEnv 构造非交互式 Git 子进程环境变量：始终禁用终端交互提示（GIT_TERMINAL_PROMPT=0），
// 并在存在密钥时生成一次性 GIT_ASKPASS 脚本，调用方必须 defer cleanup() 确保临时脚本用完即删。
func gitAuthEnv(secret string) ([]string, func(), error) {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if strings.TrimSpace(secret) == "" {
		return env, func() {}, nil
	}
	askpassFile, cleanup, err := writeAskPassScript("oauth2", secret)
	if err != nil {
		return nil, func() {}, err
	}
	env = append(env, "GIT_ASKPASS="+askpassFile)
	return env, cleanup, nil
}

// writeAskPassScript 在系统临时目录创建仅当前用户可读执行（0700）的 POSIX sh 脚本，
// 对单引号做 POSIX 安全转义，按 Git 询问提示返回用户名或令牌，避免凭据暴露在进程命令行或仓库配置中。
func writeAskPassScript(username, secret string) (string, func(), error) {
	f, err := os.CreateTemp("", "lg-git-askpass-*.sh")
	if err != nil {
		return "", nil, err
	}
	escUser := strings.ReplaceAll(username, `'`, `'\''`)
	escSec := strings.ReplaceAll(secret, `'`, `'\''`)
	script := "#!/bin/sh\ncase \"$1\" in\n  *[Uu]sername*) printf '%s\\n' '" + escUser + "' ;;\n  *) printf '%s\\n' '" + escSec + "' ;;\nesac\n"
	if _, err := f.WriteString(script); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", nil, err
	}
	if err := f.Chmod(0o700); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", nil, err
	}
	_ = f.Close()
	return f.Name(), func() { _ = os.Remove(f.Name()) }, nil
}

func runGitEnv(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("%s", msg)
	}
	return stdout.String(), nil
}
