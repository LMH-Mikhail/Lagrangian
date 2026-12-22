// Package github 实现面向 GitHub REST API v3（github.com 与 GitHub Enterprise Server）的
// L2 components.CodeHost 适配器。
//
// 认证与兼容策略：
//   - 认证方式为 Personal Access Token（Bearer Token），HTTP Git 克隆用户名通过驱动注册表声明为 x-access-token；
//   - 将 GitHub Pull Request 映射为统一的 MergeRequest 模型（区分 open/closed/merged，状态口径与 GitLab 对齐）；
//   - 查询远端分支提交时，若目标分支在 PR 合并后已被删除，自动回退检索对应 head 分支的已关闭 PR 提交列表；
//   - 支持 bare 仓库名（自动按配置用户名或 /user 登录名补全 owner）、HTTPS/SSH URL 与 owner/repo 多种输入格式。
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
)

type Config struct {
	ID       string
	Name     string
	BaseURL  string // defaults to https://api.github.com
	AuthType string // "pat"
	Username string
	Secret   string
}

type Client struct {
	cfg  Config
	http *http.Client
}

type Project = components.CodeHostProject

var _ components.CodeHost = (*Client)(nil)

func init() {
	components.RegisterCodeHostDriver(components.CodeHostDriverSpec{
		Driver:             "github",
		SupportedAuthTypes: []string{"pat"},
		DefaultAuthType:    "pat",
		GitHTTPUsername:    "x-access-token",
		NormalizeBaseURL:   NormalizeBaseURL,
		ProjectWebURL: func(baseURL, fullPath string) string {
			return "https://github.com/" + strings.TrimLeft(strings.TrimSpace(fullPath), "/")
		},
		NewClient: func(cfg components.DriverConfig) components.CodeHost {
			return New(Config{
				ID:       cfg.ID,
				Name:     cfg.Name,
				BaseURL:  cfg.BaseURL,
				AuthType: cfg.AuthType,
				Username: cfg.Username,
				Secret:   cfg.Secret,
			})
		},
	})
}

// NormalizeBaseURL 规整 GitHub API 地址：留空或传入网页主域名 github.com 时自动映射为 https://api.github.com，
// 自建 GitHub Enterprise Server 地址则保留用户配置并去除尾部斜杠。
func NormalizeBaseURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if u == "" || strings.EqualFold(u, "https://github.com") || strings.EqualFold(u, "http://github.com") {
		return "https://api.github.com"
	}
	return u
}

func New(cfg Config) *Client {
	cfg.BaseURL = NormalizeBaseURL(cfg.BaseURL)
	return &Client{
		cfg:  cfg,
		http: &http.Client{Timeout: 20 * time.Second},
	}
}

func (c *Client) ID() string            { return c.cfg.ID }
func (c *Client) Kind() components.Kind { return components.KindCodeHost }
func (c *Client) Driver() string        { return "github" }
func (c *Client) Name() string          { return c.cfg.Name }

func (c *Client) Health(ctx context.Context) components.Status {
	user, err := c.TestConnection(ctx)
	now := time.Now().UTC()
	if err != nil {
		return components.Status{
			ID:        c.cfg.ID,
			Kind:      components.KindCodeHost,
			Driver:    "github",
			Name:      c.cfg.Name,
			Enabled:   true,
			State:     components.HealthDegraded,
			Detail:    err.Error(),
			CheckedAt: now,
		}
	}
	return components.Status{
		ID:        c.cfg.ID,
		Kind:      components.KindCodeHost,
		Driver:    "github",
		Name:      c.cfg.Name,
		Enabled:   true,
		State:     components.HealthReady,
		Detail:    fmt.Sprintf("已连接 GitHub (%s)", user),
		CheckedAt: now,
	}
}

// TestConnection 调用 GET /user 验证 PAT 有效性与当前归属账号。
func (c *Client) TestConnection(ctx context.Context) (string, error) {
	var resp struct {
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	if err := c.getJSON(ctx, "/user", nil, &resp); err != nil {
		return "", err
	}
	if resp.Login != "" {
		return resp.Login, nil
	}
	if resp.Name != "" {
		return resp.Name, nil
	}
	return "authenticated", nil
}

// ListProjects returns repositories accessible to the authenticated user.
func (c *Client) ListProjects(ctx context.Context, search string, limit int) ([]Project, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	needle := strings.ToLower(strings.TrimSpace(search))
	out := make([]Project, 0, min(limit, 100))
	seen := make(map[string]bool, min(limit, 100))
	for page := 1; len(out) < limit && page <= 10; page++ {
		perPage := 100
		if needle == "" {
			if rem := limit - len(out); rem < perPage {
				perPage = rem
			}
		}
		q := url.Values{}
		q.Set("sort", "updated")
		q.Set("per_page", strconv.Itoa(perPage))
		q.Set("page", strconv.Itoa(page))
		var raw []struct {
			ID            int    `json:"id"`
			Name          string `json:"name"`
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
			HTMLURL       string `json:"html_url"`
		}
		if err := c.getJSON(ctx, "/user/repos", q, &raw); err != nil {
			if page == 1 {
				return nil, err
			}
			break
		}
		for _, r := range raw {
			if needle != "" && !strings.Contains(strings.ToLower(r.FullName), needle) && !strings.Contains(strings.ToLower(r.Name), needle) {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(r.FullName))
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, Project{
				ID:                r.ID,
				Name:              r.Name,
				PathWithNamespace: r.FullName,
				DefaultBranch:     r.DefaultBranch,
				WebURL:            r.HTMLURL,
			})
			if len(out) >= limit {
				break
			}
		}
		if len(raw) < perPage {
			break
		}
	}
	return out, nil
}


// ListMergeRequests satisfies components.CodeHost using GitHub Pull Requests.
func (c *Client) ListMergeRequests(ctx context.Context, project string, state string) ([]components.MergeRequest, error) {
	return c.QueryPullRequests(ctx, project, "all", state, "", 20)
}

// QueryMergeRequests adapts GitHub pull request queries to the unified components.CodeHost contract.
func (c *Client) QueryMergeRequests(ctx context.Context, project, scope, state, search string, limit int) ([]components.MergeRequest, error) {
	return c.QueryPullRequests(ctx, project, scope, state, search, limit)
}

// QueryPullRequests 按指定仓库（/repos/{owner}/{repo}/pulls）或全局检索（/search/issues）查询 PR，
// 并将 GitHub 仅有的 open/closed 状态结合 merged_at 归一化为 open / merged / closed。
func (c *Client) QueryPullRequests(ctx context.Context, repo, scope, state, search string, perPage int) ([]components.MergeRequest, error) {
	if perPage <= 0 || perPage > 100 {
		perPage = 20
	}
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	stateNorm := strings.ToLower(strings.TrimSpace(state))

	if repo != "" {
		owner, name, ok := splitRepo(repo)
		if !ok {
			return nil, fmt.Errorf("GitHub 仓库路径格式应为 owner/repo，当前为 %q", repo)
		}
		ghState := "open"
		switch stateNorm {
		case "", "opened", "open":
			ghState = "open"
		case "merged", "closed":
			ghState = "closed"
		case "all":
			ghState = "all"
		}
		q := url.Values{}
		q.Set("state", ghState)
		q.Set("sort", "updated")
		q.Set("direction", "desc")
		q.Set("per_page", strconv.Itoa(perPage))

		var raw []struct {
			Number    int    `json:"number"`
			Title     string `json:"title"`
			State     string `json:"state"`
			MergedAt  string `json:"merged_at"`
			UpdatedAt string `json:"updated_at"`
			HTMLURL   string `json:"html_url"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
			Head struct {
				Ref string `json:"ref"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		}
		path := fmt.Sprintf("/repos/%s/%s/pulls", url.PathEscape(owner), url.PathEscape(name))
		if err := c.getJSON(ctx, path, q, &raw); err != nil {
			return nil, err
		}
		needle := strings.ToLower(strings.TrimSpace(search))
		out := make([]components.MergeRequest, 0, len(raw))
		for _, pr := range raw {
			effectiveState := pr.State
			if pr.MergedAt != "" {
				effectiveState = "merged"
			}
			if stateNorm == "merged" && effectiveState != "merged" {
				continue
			}
			if stateNorm == "closed" && effectiveState == "merged" {
				continue
			}
			if needle != "" && !strings.Contains(strings.ToLower(pr.Title), needle) {
				continue
			}
			out = append(out, components.MergeRequest{
				ID:             fmt.Sprintf("%s#%d", repo, pr.Number),
				Title:          pr.Title,
				State:          effectiveState,
				SourceBranch:   pr.Head.Ref,
				TargetBranch:   pr.Base.Ref,
				WebURL:         pr.HTMLURL,
				UpdatedAt:      pr.UpdatedAt,
				AuthorUsername: pr.User.Login,
			})
		}
		return out, nil
	}

	// Global PR search via GET /search/issues
	terms := []string{"is:pr"}
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "assigned_to_me":
		terms = append(terms, "assignee:@me")
	case "created_by_me":
		terms = append(terms, "author:@me")
	default:
		terms = append(terms, "involves:@me")
	}
	switch stateNorm {
	case "", "opened", "open":
		terms = append(terms, "is:open")
	case "merged":
		terms = append(terms, "is:merged")
	case "closed":
		terms = append(terms, "is:closed", "is:unmerged")
	}
	if kw := strings.TrimSpace(search); kw != "" {
		terms = append(terms, kw)
	}
	q := url.Values{}
	q.Set("q", strings.Join(terms, " "))
	q.Set("sort", "updated")
	q.Set("order", "desc")
	q.Set("per_page", strconv.Itoa(perPage))

	var resp struct {
		Items []struct {
			Number    int    `json:"number"`
			Title     string `json:"title"`
			State     string `json:"state"`
			UpdatedAt string `json:"updated_at"`
			HTMLURL   string `json:"html_url"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
			PullRequest *struct {
				MergedAt string `json:"merged_at"`
			} `json:"pull_request"`
			RepositoryURL string `json:"repository_url"`
		} `json:"items"`
	}
	if err := c.getJSON(ctx, "/search/issues", q, &resp); err != nil {
		return nil, err
	}
	out := make([]components.MergeRequest, 0, len(resp.Items))
	for _, it := range resp.Items {
		st := it.State
		if it.PullRequest != nil && it.PullRequest.MergedAt != "" {
			st = "merged"
		}
		prefix := extractRepoFromAPIURL(it.RepositoryURL)
		id := fmt.Sprintf("#%d", it.Number)
		if prefix != "" {
			id = fmt.Sprintf("%s#%d", prefix, it.Number)
		}
		out = append(out, components.MergeRequest{
			ID:             id,
			Title:          it.Title,
			State:          st,
			WebURL:         it.HTMLURL,
			UpdatedAt:      it.UpdatedAt,
			AuthorUsername: it.User.Login,
		})
	}
	return out, nil
}


// ListRemoteCommits 查询指定分支的远端提交记录；若该分支在 PR 合并后已被删除导致直接查询失败或为空，
// 自动回退到最近关闭的 PR 列表中按 head.ref 匹配并拉取该 PR 的提交列表，并支持按作者别名过滤。
func (c *Client) ListRemoteCommits(ctx context.Context, project, branch string, authors []string) ([]components.RemoteCommit, error) {
	project = strings.TrimSpace(project)
	branch = strings.TrimSpace(branch)
	if project == "" || branch == "" {
		return nil, fmt.Errorf("GitHub 仓库路径（owner/repo）与分支名不能为空")
	}
	owner, name, ok := splitRepo(project)
	if !ok && !strings.Contains(project, "/") && !strings.Contains(project, ":") {
	// 仅传裸仓库名（如 "repo"）时，按配置 Username 或 /user 登录名推断默认 owner。
		inferredOwner := strings.TrimSpace(c.cfg.Username)
		if inferredOwner == "" {
			var me struct {
				Login string `json:"login"`
			}
			if err := c.getJSON(ctx, "/user", nil, &me); err == nil {
				inferredOwner = strings.TrimSpace(me.Login)
			}
		}
		if inferredOwner != "" {
			owner, name, ok = inferredOwner, strings.TrimSuffix(project, ".git"), true
		}
	}
	if !ok {
		return nil, fmt.Errorf("GitHub 仓库路径格式应为 owner/repo（或完整仓库 URL），当前输入为 %q", project)
	}
	q := url.Values{}
	q.Set("sha", branch)
	q.Set("per_page", "50")

	type rawCommit struct {
		SHA     string `json:"sha"`
		HTMLURL string `json:"html_url"`
		Commit  struct {
			Message string `json:"message"`
			Author  struct {
				Name  string `json:"name"`
				Email string `json:"email"`
				Date  string `json:"date"`
			} `json:"author"`
		} `json:"commit"`
		Author *struct {
			Login string `json:"login"`
		} `json:"author"`
	}

	var raw []rawCommit
	commitsPath := fmt.Sprintf("/repos/%s/%s/commits", url.PathEscape(owner), url.PathEscape(name))
	err := c.getJSON(ctx, commitsPath, q, &raw)
	if err != nil || len(raw) == 0 {
		// 回退策略：分支可能在 PR 合并后已被删除，改查 closed PR 中 head.ref 匹配的提交记录。
		prQ := url.Values{}
		prQ.Set("state", "closed")
		prQ.Set("per_page", "30")
		var prs []struct {
			Number int `json:"number"`
			Head   struct {
				Ref string `json:"ref"`
			} `json:"head"`
		}
		prPath := fmt.Sprintf("/repos/%s/%s/pulls", url.PathEscape(owner), url.PathEscape(name))
		if prErr := c.getJSON(ctx, prPath, prQ, &prs); prErr == nil {
			for _, pr := range prs {
				if pr.Head.Ref != branch {
					continue
				}
				var prCommits []rawCommit
				prCommitPath := fmt.Sprintf("/repos/%s/%s/pulls/%d/commits", url.PathEscape(owner), url.PathEscape(name), pr.Number)
				if cErr := c.getJSON(ctx, prCommitPath, nil, &prCommits); cErr == nil && len(prCommits) > 0 {
					raw = prCommits
					err = nil
					break
				}
			}
		}
		if err != nil && len(raw) == 0 {
			return nil, err
		}
	}

	aliases := normalizeAliases(authors)
	out := make([]components.RemoteCommit, 0, len(raw))
	for _, rc := range raw {
		login := ""
		if rc.Author != nil {
			login = rc.Author.Login
		}
		if len(aliases) > 0 && !matchesAuthor(rc.Commit.Author.Name, rc.Commit.Author.Email, login, aliases) {
			continue
		}
		title := strings.SplitN(strings.TrimSpace(rc.Commit.Message), "\n", 2)[0]
		out = append(out, components.RemoteCommit{
			SHA:         rc.SHA,
			Title:       title,
			Author:      rc.Commit.Author.Name,
			CommittedAt: rc.Commit.Author.Date,
			WebURL:      rc.HTMLURL,
		})
	}
	return out, nil
}


func (c *Client) getJSON(ctx context.Context, apiPath string, query url.Values, dst any) error {
	u := c.cfg.BaseURL + apiPath
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "Lagrangian/0.2")
	if c.cfg.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Secret)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("GitHub 网络请求失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("GitHub 认证或权限失败 (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("GitHub 返回错误 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("解析 GitHub 响应失败: %w", err)
	}
	return nil
}

type BranchInfo = components.CodeHostBranch

// ListBranches returns up to perPage branches for a GitHub repository (owner/repo or bare repo name).
func (c *Client) ListBranches(ctx context.Context, project string, perPage int) ([]BranchInfo, error) {
	return c.QueryBranches(ctx, project, components.BranchQueryOptions{Sort: "name_asc", Limit: perPage})
}

// QueryBranches fetches GitHub repository branches (paginated up to limit) with optional
// case-insensitive substring search and sort order.
func (c *Client) QueryBranches(ctx context.Context, project string, opts components.BranchQueryOptions) ([]BranchInfo, error) {
	search := opts.Search
	sortMode := opts.Sort
	limit := opts.Limit
	owner, repoName, ok := splitRepo(project)
	if !ok {
		return nil, fmt.Errorf("GitHub 仓库路径无效: %q", project)
	}
	if owner == "" {
		owner = strings.TrimSpace(c.cfg.Username)
		if owner == "" {
			if login, err := c.TestConnection(ctx); err == nil && login != "" && login != "authenticated" {
				owner = login
			}
		}
		if owner == "" {
			return nil, fmt.Errorf("无法解析仓库 %q 的 owner，请使用 owner/repo 格式", project)
		}
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	needle := strings.ToLower(strings.TrimSpace(search))
	apiPath := fmt.Sprintf("/repos/%s/%s/branches", url.PathEscape(owner), url.PathEscape(repoName))
	type rawBranch struct {
		Name   string `json:"name"`
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	out := make([]BranchInfo, 0, min(limit, 100))
	seen := make(map[string]bool, min(limit, 100))
	for page := 1; len(out) < limit && page <= 10; page++ {
		perPage := 100
		if needle == "" && limit-len(out) < perPage {
			perPage = limit - len(out)
		}
		q := url.Values{}
		q.Set("per_page", strconv.Itoa(perPage))
		q.Set("page", strconv.Itoa(page))
		var raw []rawBranch
		if err := c.getJSON(ctx, apiPath, q, &raw); err != nil {
			if page == 1 {
				return nil, err
			}
			break
		}
		for _, b := range raw {
			if b.Name == "" || seen[b.Name] {
				continue
			}
			if needle != "" && !strings.Contains(strings.ToLower(b.Name), needle) {
				continue
			}
			seen[b.Name] = true
			out = append(out, BranchInfo{Name: b.Name, CommitSHA: b.Commit.SHA})
			if len(out) >= limit {
				break
			}
		}
		if len(raw) < perPage {
			break
		}
	}
	if strings.EqualFold(strings.TrimSpace(sortMode), "name_asc") {
		sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	}
	return out, nil
}


// CreateBranch creates a new branch on GitHub by resolving baseRef SHA and creating refs/heads/<newBranch>.
func (c *Client) CreateBranch(ctx context.Context, project, newBranch, baseRef string) (BranchInfo, error) {
	owner, repoName, ok := splitRepo(project)
	if !ok {
		return BranchInfo{}, fmt.Errorf("GitHub 仓库路径无效: %q", project)
	}
	if owner == "" {
		owner = strings.TrimSpace(c.cfg.Username)
		if owner == "" {
			if login, err := c.TestConnection(ctx); err == nil && login != "" && login != "authenticated" {
				owner = login
			}
		}
		if owner == "" {
			return BranchInfo{}, fmt.Errorf("无法解析仓库 %q 的 owner", project)
		}
	}
	newBranch = strings.TrimSpace(newBranch)
	baseRef = strings.TrimPrefix(strings.TrimSpace(baseRef), "origin/")
	if newBranch == "" || baseRef == "" {
		return BranchInfo{}, fmt.Errorf("新分支名与基准分支不能为空")
	}

	// Resolve baseRef commit SHA
	var refResp struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	refPath := fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", url.PathEscape(owner), url.PathEscape(repoName), url.PathEscape(baseRef))
	if err := c.getJSON(ctx, refPath, nil, &refResp); err != nil {
		return BranchInfo{}, fmt.Errorf("解析基准分支 %s 失败: %w", baseRef, err)
	}
	sha := strings.TrimSpace(refResp.Object.SHA)
	if sha == "" {
		return BranchInfo{}, fmt.Errorf("基准分支 %s 未返回有效 SHA", baseRef)
	}

	var created struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	createPath := fmt.Sprintf("/repos/%s/%s/git/refs", url.PathEscape(owner), url.PathEscape(repoName))
	if err := c.postJSON(ctx, createPath, map[string]string{
		"ref": "refs/heads/" + newBranch,
		"sha": sha,
	}, &created); err != nil {
		return BranchInfo{}, err
	}
	return BranchInfo{Name: newBranch, CommitSHA: created.Object.SHA}, nil
}

func (c *Client) postJSON(ctx context.Context, apiPath string, payload any, dst any) error {
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+apiPath, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "Lagrangian/0.2")
	if c.cfg.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Secret)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("GitHub 网络请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("GitHub 认证或权限失败 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("GitHub 返回错误 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if dst != nil && len(body) > 0 {
		if err := json.Unmarshal(body, dst); err != nil {
			return fmt.Errorf("解析 GitHub 响应失败: %w", err)
		}
	}
	return nil
}

func splitRepo(repo string) (string, string, bool) {
	s := strings.TrimSpace(repo)
	if s == "" {
		return "", "", false
	}
	// Handle SSH form: git@github.com:owner/repo(.git)
	if idx := strings.Index(s, ":"); idx > 0 && !strings.Contains(s[:idx], "/") && !strings.HasPrefix(s, "http") {
		s = s[idx+1:]
	}
	// Handle HTTPS/HTTP URLs: https://github.com/owner/repo(.git|/tree/...)
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if u, err := url.Parse(s); err == nil {
			s = u.Path
		}
	}
	s = strings.Trim(strings.TrimSpace(s), "/")
	parts := strings.Split(s, "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], strings.TrimSuffix(parts[1], ".git"), true
}

func extractRepoFromAPIURL(repoURL string) string {
	idx := strings.Index(repoURL, "/repos/")
	if idx < 0 {
		return ""
	}
	return strings.Trim(repoURL[idx+len("/repos/"):], "/")
}

func normalizeAliases(in []string) []string {
	out := make([]string, 0, len(in))
	for _, a := range in {
		if t := strings.ToLower(strings.TrimSpace(a)); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func matchesAuthor(name, email, login string, aliases []string) bool {
	ln := strings.ToLower(strings.TrimSpace(name))
	le := strings.ToLower(strings.TrimSpace(email))
	ll := strings.ToLower(strings.TrimSpace(login))
	for _, a := range aliases {
		if ln == a || le == a || ll == a || strings.Contains(le, a) {
			return true
		}
	}
	return false
}


// CompareBranchCommits 使用 GitHub 三点比较（from...to）仅返回 toRef 相对 fromRef 的独占提交，
// 避免主分支合入后的历史提交干扰特性分支变更统计。
func (c *Client) CompareBranchCommits(ctx context.Context, project, fromRef, toRef string) ([]components.RemoteCommit, error) {
	owner, name, ok := splitRepo(project)
	from := strings.TrimSpace(fromRef)
	to := strings.TrimSpace(toRef)
	if !ok || from == "" || to == "" || from == to {
		return nil, nil
	}
	repo := owner + "/" + name
	var resp struct {
		Commits []struct {
			SHA     string `json:"sha"`
			HTMLURL string `json:"html_url"`
			Commit  struct {
				Message string `json:"message"`
				Author  struct {
					Name  string `json:"name"`
					Email string `json:"email"`
					Date  string `json:"date"`
				} `json:"author"`
			} `json:"commit"`
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
		} `json:"commits"`
	}
	apiPath := fmt.Sprintf("/repos/%s/compare/%s...%s", repo, url.PathEscape(from), url.PathEscape(to))
	if err := c.getJSON(ctx, apiPath, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]components.RemoteCommit, 0, len(resp.Commits))
	for _, cm := range resp.Commits {
		title := strings.TrimSpace(strings.Split(cm.Commit.Message, "\n")[0])
		author := strings.TrimSpace(cm.Commit.Author.Name)
		if cm.Author != nil && strings.TrimSpace(cm.Author.Login) != "" && author == "" {
			author = strings.TrimSpace(cm.Author.Login)
		}
		out = append(out, components.RemoteCommit{
			SHA:         cm.SHA,
			Title:       title,
			Author:      author,
			AuthorEmail: strings.TrimSpace(cm.Commit.Author.Email),
			CommittedAt: cm.Commit.Author.Date,
			WebURL:      cm.HTMLURL,
		})
	}
	return out, nil
}

// GetCurrentUser resolves the authenticated GitHub user identity for this connection's token.
func (c *Client) GetCurrentUser(ctx context.Context) (components.CodeHostUser, error) {
	var raw struct {
		Login string `json:"login"`
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if err := c.getJSON(ctx, "/user", nil, &raw); err != nil {
		return components.CodeHostUser{}, err
	}
	return components.CodeHostUser{
		Username: strings.TrimSpace(raw.Login),
		Name:     strings.TrimSpace(raw.Name),
		Email:    strings.TrimSpace(raw.Email),
	}, nil
}

// ListMergeRequestsByBranch lists all GitHub PRs (open/merged/closed) whose
// head branch matches branchName in owner/repo.
func (c *Client) ListMergeRequestsByBranch(ctx context.Context, project, branchName string) ([]components.MergeRequest, error) {
	owner, name, ok := splitRepo(project)
	br := strings.TrimSpace(branchName)
	if !ok || br == "" {
		return nil, nil
	}
	repo := owner + "/" + name
	q := url.Values{}
	q.Set("state", "all")
	q.Set("head", owner+":"+br)
	q.Set("per_page", "20")

	var raw []struct {
		Number   int    `json:"number"`
		Title    string `json:"title"`
		State    string `json:"state"`
		MergedAt string `json:"merged_at"`
		HTMLURL  string `json:"html_url"`
		User     struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := c.getJSON(ctx, fmt.Sprintf("/repos/%s/pulls", repo), q, &raw); err != nil {
		return nil, err
	}
	out := make([]components.MergeRequest, 0, len(raw))
	for _, pr := range raw {
		st := pr.State
		if pr.MergedAt != "" {
			st = "merged"
		} else if st == "open" {
			st = "opened"
		}
		out = append(out, components.MergeRequest{
			ID:             fmt.Sprintf("%s#%d", repo, pr.Number),
			Title:          pr.Title,
			State:          st,
			SourceBranch:   pr.Head.Ref,
			TargetBranch:   pr.Base.Ref,
			WebURL:         pr.HTMLURL,
			AuthorUsername: strings.TrimSpace(pr.User.Login),
		})
	}
	return out, nil
}

// GetMergeRequestByKeyOrURL fetches a single GitHub PR by key ("owner/repo#42")
// or HTML URL ("https://github.com/owner/repo/pull/42").
func (c *Client) GetMergeRequestByKeyOrURL(ctx context.Context, remoteKey, webURL string) (*components.MergeRequest, error) {
	repo, num := parseGitHubPRRef(remoteKey, webURL)
	if repo == "" || num == "" {
		return nil, fmt.Errorf("无法解析 GitHub PR 仓库与编号 (%q)", remoteKey)
	}
	var pr struct {
		Number   int    `json:"number"`
		Title    string `json:"title"`
		State    string `json:"state"`
		MergedAt string `json:"merged_at"`
		HTMLURL  string `json:"html_url"`
		Head     struct {
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := c.getJSON(ctx, fmt.Sprintf("/repos/%s/pulls/%s", repo, num), nil, &pr); err != nil {
		return nil, err
	}
	st := pr.State
	if pr.MergedAt != "" {
		st = "merged"
	} else if st == "open" {
		st = "opened"
	}
	return &components.MergeRequest{
		ID:           fmt.Sprintf("%s#%d", repo, pr.Number),
		Title:        pr.Title,
		State:        st,
		SourceBranch: pr.Head.Ref,
		TargetBranch: pr.Base.Ref,
		WebURL:       pr.HTMLURL,
	}, nil
}

func parseGitHubPRRef(remoteKey, webURL string) (repo, num string) {
	if u := strings.TrimSpace(webURL); u != "" {
		if parsed, err := url.Parse(u); err == nil {
			parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
			if len(parts) >= 4 && parts[2] == "pull" {
				return parts[0] + "/" + parts[1], parts[3]
			}
		}
	}
	k := strings.TrimSpace(remoteKey)
	if idx := strings.LastIndex(k, "#"); idx > 0 {
		if owner, name, ok := splitRepo(k[:idx]); ok {
			return owner + "/" + name, strings.TrimSpace(k[idx+1:])
		}
	}
	return "", ""
}

type TreeEntry = components.CodeHostTreeEntry

func encodeGitHubContentPath(p string) string {
	clean := strings.Trim(strings.TrimSpace(p), "/")
	if clean == "" {
		return ""
	}
	parts := strings.Split(clean, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return "/" + strings.Join(parts, "/")
}

func (c *Client) ListTree(ctx context.Context, project, ref, dirPath string) ([]TreeEntry, error) {
	owner, repoName, ok := splitRepo(project)
	if !ok {
		return nil, fmt.Errorf("GitHub 仓库路径无效: %q", project)
	}
	q := url.Values{}
	if strings.TrimSpace(ref) != "" {
		q.Set("ref", strings.TrimSpace(ref))
	}
	apiPath := fmt.Sprintf("/repos/%s/%s/contents%s", url.PathEscape(owner), url.PathEscape(repoName), encodeGitHubContentPath(dirPath))
	var raw []struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Type string `json:"type"`
		Size int64  `json:"size"`
	}
	if err := c.getJSON(ctx, apiPath, q, &raw); err != nil {
		return nil, err
	}
	out := make([]TreeEntry, 0, len(raw))
	for _, item := range raw {
		typ := "file"
		if item.Type == "dir" {
			typ = "dir"
		}
		out = append(out, TreeEntry{
			Name: item.Name,
			Path: item.Path,
			Type: typ,
			Size: item.Size,
		})
	}
	return out, nil
}

// GetFileRaw 通过 Accept: application/vnd.github.raw+json 直接读取远端文件原始字节流（跳过 Base64 解码），
// 并使用 maxBytes+1 有界读取以准确探测是否发生截断，防止大文件撑爆内存。
func (c *Client) GetFileRaw(ctx context.Context, project, ref, filePath string, maxBytes int64) ([]byte, bool, error) {
	owner, repoName, ok := splitRepo(project)
	if !ok {
		return nil, false, fmt.Errorf("GitHub 仓库路径无效: %q", project)
	}
	cleanFile := strings.Trim(strings.TrimSpace(filePath), "/")
	if cleanFile == "" {
		return nil, false, fmt.Errorf("文件路径不能为空")
	}
	if maxBytes <= 0 {
		maxBytes = 2 << 20
	}
	q := url.Values{}
	if strings.TrimSpace(ref) != "" {
		q.Set("ref", strings.TrimSpace(ref))
	}
	u := fmt.Sprintf("%s/repos/%s/%s/contents%s", c.cfg.BaseURL, url.PathEscape(owner), url.PathEscape(repoName), encodeGitHubContentPath(cleanFile))
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/vnd.github.raw+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "Lagrangian/0.2")
	if c.cfg.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Secret)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("GitHub 读取文件网络失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, false, fmt.Errorf("GitHub 认证或权限失败 (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, fmt.Errorf("远端文件不存在: %s", cleanFile)
	}
	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, false, fmt.Errorf("GitHub 读取文件失败 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	truncated := int64(len(buf)) > maxBytes
	if truncated {
		buf = buf[:maxBytes]
	}
	return buf, truncated, nil
}
