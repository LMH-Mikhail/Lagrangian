// 文件职责：为本机自主执行（local_runner）将远端/非本机目标仓库解析并同步为可用的本地 Git 镜像。
// 关键不变量：按镜像目录粒度加互斥锁防止并发 clone/fetch 破坏 Git 对象库；
// 鉴权凭据仅通过临时 0700 权限的 GIT_ASKPASS 脚本注入并在命令结束后立即删除，严禁写入 remote URL 或日志。

package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

var (
	repoMirrorMu    sync.Mutex
	repoMirrorLocks = map[string]*sync.Mutex{}
)

// lockRepoMirror 按镜像目录路径提供细粒度互斥锁，避免并发任务同时 clone/fetch 同一托管镜像产生 Git 锁冲突。
func lockRepoMirror(key string) func() {
	repoMirrorMu.Lock()
	m, ok := repoMirrorLocks[key]
	if !ok {
		m = &sync.Mutex{}
		repoMirrorLocks[key] = m
	}
	repoMirrorMu.Unlock()
	m.Lock()
	return m.Unlock
}

func isLocalGitRepo(dir string) bool {
	p := strings.TrimSpace(dir)
	if p == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(p, ".git"))
	return err == nil && st != nil
}

func expandHomePath(p string) string {
	trimmed := strings.TrimSpace(p)
	if strings.HasPrefix(trimmed, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, trimmed[2:])
		}
	}
	return trimmed
}

func sanitizeMirrorSlug(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "ssh://")
	s = strings.TrimSuffix(s, ".git")
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		case r == '/' || r == ':' || r == '@':
			b.WriteString("__")
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_.")
	if out == "" {
		return "repo"
	}
	return out
}

func looksLikeGitURL(raw string) bool {
	l := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(l, "https://") ||
		strings.HasPrefix(l, "http://") ||
		strings.HasPrefix(l, "ssh://") ||
		strings.HasPrefix(l, "git@")
}

func normalizeCloneURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if (strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) && !strings.HasSuffix(u, ".git") {
		u += ".git"
	}
	return u
}

func (s *Service) resolveCodeHostGitCredentials(ctx context.Context, conn domain.IntegrationConnection) (username, secret string, err error) {
	if spec, ok := components.GetCodeHostDriver(conn.Driver); ok {
		sec, rerr := s.resolveCodeHostEffectiveSecret(ctx, conn, spec)
		if rerr != nil {
			return "", "", rerr
		}
		if strings.TrimSpace(conn.Username) != "" && conn.AuthType == "basic" {
			return conn.Username, sec, nil
		}
		user := strings.TrimSpace(spec.GitHTTPUsername)
		if user == "" {
			user = "oauth2"
		}
		return user, sec, nil
	}
	sec, _ := s.resolveSecret(conn.SecretRef)
	if strings.TrimSpace(conn.Username) != "" && conn.AuthType == "basic" {
		return conn.Username, sec, nil
	}
	return "oauth2", sec, nil
}

// writeGitAskPass 生成仅限当前用户可读执行的临时 GIT_ASKPASS 脚本向 git 提供凭据；
// 相比将密钥拼接进克隆 URL，可避免明文 Token 落入 .git/config、进程参数列表或错误日志。
func writeGitAskPass(username, secret string) (string, func(), error) {
	f, err := os.CreateTemp("", "lg-repo-askpass-*.sh")
	if err != nil {
		return "", func() {}, err
	}
	escUser := strings.ReplaceAll(username, `'`, `'\''`)
	escSec := strings.ReplaceAll(secret, `'`, `'\''`)
	script := "#!/bin/sh\ncase \"$1\" in\n  *[Uu]sername*) printf '%s\\n' '" + escUser + "' ;;\n  *) printf '%s\\n' '" + escSec + "' ;;\nesac\n"
	if _, err := f.WriteString(script); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", func() {}, err
	}
	if err := f.Chmod(0o700); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", func() {}, err
	}
	_ = f.Close()
	return f.Name(), func() { _ = os.Remove(f.Name()) }, nil
}

func runGitWithEnv(ctx context.Context, env []string, args ...string) (string, error) {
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
		return strings.TrimSpace(stdout.String()), errors.New(msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// ensureManagedRepoMirror 在 <data_dir>/repo-mirrors/ 下维护目标远端仓库的托管本地副本；
// 离线场景下若本地镜像已缓存目标基线分支，fetch 失败仍允许降级继续执行。
func (s *Service) ensureManagedRepoMirror(ctx context.Context, cfg config.Config, store *storage.Store, remoteURL, connID, slug, baseBranch string) (string, error) {
	cloneURL := normalizeCloneURL(remoteURL)
	if cloneURL == "" {
		return "", errors.New("缺少远端仓库克隆地址")
	}
	mirrorRoot := filepath.Join(cfg.Storage.DataDir, "repo-mirrors")
	if err := os.MkdirAll(mirrorRoot, 0o755); err != nil {
		return "", fmt.Errorf("创建托管镜像目录失败: %w", err)
	}
	if strings.TrimSpace(slug) == "" {
		slug = cloneURL
	}
	mirrorDir := filepath.Join(mirrorRoot, sanitizeMirrorSlug(slug))
	unlock := lockRepoMirror(mirrorDir)
	defer unlock()

	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if strings.TrimSpace(connID) != "" {
		if conn, err := store.GetConnection(ctx, connID); err == nil {
			user, secret, credErr := s.resolveCodeHostGitCredentials(ctx, conn)
			if credErr == nil && strings.TrimSpace(secret) != "" {
				if apFile, cleanup, apErr := writeGitAskPass(user, secret); apErr == nil {
					defer cleanup()
					env = append(env, "GIT_ASKPASS="+apFile)
				}
			}
		}
	}

	if !isLocalGitRepo(mirrorDir) {
		_ = os.RemoveAll(mirrorDir)
		if _, err := runGitWithEnv(ctx, env, "clone", cloneURL, mirrorDir); err != nil {
			return "", fmt.Errorf("自动克隆远端仓库 %s 失败: %w", slug, err)
		}
	} else {
		_, _ = runGitWithEnv(ctx, env, "-C", mirrorDir, "worktree", "prune")
		if _, err := runGitWithEnv(ctx, env, "-C", mirrorDir, "fetch", "origin", "--prune"); err != nil {
			// 尽力同步远端；若网络离线但本地镜像已存在目标基线分支，仍允许继续基于本地副本创建 Worktree。
			if baseBranch != "" {
				if _, vErr := runGitWithEnv(ctx, env, "-C", mirrorDir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+baseBranch); vErr != nil {
					return "", fmt.Errorf("同步远端仓库 %s 最新分支失败: %w", slug, err)
				}
			}
		}
	}
	if b := strings.TrimSpace(baseBranch); b != "" {
		_, _ = runGitWithEnv(ctx, env, "-C", mirrorDir, "fetch", "origin", b)
	}
	return mirrorDir, nil
}

// resolveRunReposForLocalExecution 按优先级将 AutoRun 中的目标仓库解析为本机真实 Git 目录：
// 优先复用本机已有本地仓库 -> 其次自动镜像克隆/同步已登记的 remote_host 仓库 -> 最后兜底支持裸 Git URL。
func (s *Service) resolveRunReposForLocalExecution(ctx context.Context, store *storage.Store, cfg config.Config, run domain.AutoRun) (domain.AutoRun, error) {
	if len(run.Contract.Repos) == 0 && strings.TrimSpace(run.RepoPath) == "" {
		return run, nil
	}

	wsRepos, _ := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})

	resolveOne := func(repoName, rawPath, baseBranch string) (string, string, error) {
		rp := expandHomePath(rawPath)
		name := strings.TrimSpace(repoName)
		if name == "" && rp != "" {
			name = filepath.Base(strings.TrimRight(rp, "/"))
		}
		if rp != "" && isLocalGitRepo(rp) {
			return name, rp, nil
		}

		lowerRaw := strings.ToLower(strings.TrimRight(rp, "/"))
		lowerName := strings.ToLower(name)

		// Priority A: existing local clone registered in workspace_repos on this host
		for _, wr := range wsRepos {
			if wr.SourceMode == "remote_host" || strings.TrimSpace(wr.RepoPath) == "" {
				continue
			}
			candPath := expandHomePath(wr.RepoPath)
			if !isLocalGitRepo(candPath) {
				continue
			}
			wrName := strings.ToLower(strings.TrimSpace(wr.Name))
			wrBase := strings.ToLower(filepath.Base(strings.TrimRight(candPath, "/")))
			if (lowerName != "" && (wrName == lowerName || wrBase == lowerName)) ||
				(lowerRaw != "" && strings.ToLower(candPath) == lowerRaw) {
				return wr.Name, candPath, nil
			}
		}

		// Priority B: remote_host workspace_repo -> auto-clone / fetch into managed repo-mirrors
		for _, wr := range wsRepos {
			if strings.TrimSpace(wr.RemoteURL) == "" {
				continue
			}
			wrPath := strings.ToLower(strings.TrimRight(strings.TrimSpace(wr.RepoPath), "/"))
			wrName := strings.ToLower(strings.TrimSpace(wr.Name))
			matched := (lowerRaw != "" && wrPath == lowerRaw) ||
				(lowerRaw != "" && strings.ToLower(strings.TrimRight(wr.RemoteURL, "/")) == lowerRaw) ||
				(lowerName != "" && (wrName == lowerName || strings.HasSuffix(wrPath, "/"+lowerName)))
			if !matched {
				continue
			}
			slug := wr.RepoPath
			if strings.TrimSpace(slug) == "" {
				slug = wr.Name
			}
			mirrorDir, err := s.ensureManagedRepoMirror(ctx, cfg, store, wr.RemoteURL, wr.ConnectionID, slug, baseBranch)
			if err != nil {
				return "", "", err
			}
			if name == "" {
				name = wr.Name
			}
			return name, mirrorDir, nil
		}

		// Priority C: rawPath itself is a Git clone URL
		if looksLikeGitURL(rp) {
			mirrorDir, err := s.ensureManagedRepoMirror(ctx, cfg, store, rp, "", rp, baseBranch)
			if err != nil {
				return "", "", err
			}
			return name, mirrorDir, nil
		}

		return "", "", fmt.Errorf("仓库 %q 的路径 %q 在当前执行主机上不存在，且未在「项目与代码」中匹配到可自动镜像的远端仓库", name, rawPath)
	}

	if len(run.Contract.Repos) > 0 {
		resolved := make([]domain.RunRepoTarget, len(run.Contract.Repos))
		copy(resolved, run.Contract.Repos)
		for i := range resolved {
			name, path, err := resolveOne(resolved[i].RepoName, resolved[i].RepoPath, resolved[i].BaseBranch)
			if err != nil {
				return run, err
			}
			resolved[i].RepoName = name
			resolved[i].RepoPath = path
		}
		run.Contract.Repos = resolved
		run.RepoPath = resolved[0].RepoPath
		return run, nil
	}

	_, path, err := resolveOne(filepath.Base(strings.TrimRight(run.RepoPath, "/")), run.RepoPath, run.BaseBranch)
	if err != nil {
		return run, err
	}
	run.RepoPath = path
	return run, nil
}
