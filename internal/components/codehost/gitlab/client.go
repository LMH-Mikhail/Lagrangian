// Package gitlab 实现面向 GitLab REST API v4 的 L2 components.CodeHost 与
// components.MergeRequestCommitLister 适配器。
//
// 认证与上游兼容策略：
//   - 同时支持 Personal Access Token（PRIVATE-TOKEN 请求头）与 OAuth2 密码授权（/oauth/token 换取
//     Bearer access_token + refresh_token 刷新），HTTP Git 克隆用户名通过驱动注册表声明为 oauth2；
//   - ListProjects 默认优先查 membership=true，若关键词搜索为空则自动回退到全量可见项目，兼顾内部/群组可见仓库；
//   - resolveProjectIdentifier 兼容完整 HTTPS/SSH URL（含 /-/tree 等路径）、group/repo、数字 ID 与裸短仓库名；
//   - ListRemoteCommits 在源分支已随 MR 合并删除时，自动回退按 source_branch 查询已合并 MR 的提交列表并去重；
//   - CompareBranchCommits 显式传 straight=false 使用三点比较语义，仅返回目标分支相对基准分支的新增提交。
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
)

type Config struct {
	ID       string
	Name     string
	BaseURL  string
	AuthType string // "pat" | "oauth_password"
	Username string
	Secret   string // PAT or OAuth2 access_token
}

type OAuthSession struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"`
}

type Client struct {
	cfg  Config
	http *http.Client
}

type Project = components.CodeHostProject

var (
	_ components.CodeHost                 = (*Client)(nil)
	_ components.MergeRequestCommitLister = (*Client)(nil)
)

func init() {
	components.RegisterCodeHostDriver(components.CodeHostDriverSpec{
		Driver:             "gitlab",
		SupportedAuthTypes: []string{"pat", "oauth_password"},
		DefaultAuthType:    "pat",
		GitHTTPUsername:    "oauth2",
		ProjectWebURL: func(baseURL, fullPath string) string {
			return strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/" + strings.TrimLeft(strings.TrimSpace(fullPath), "/")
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
		ExchangePasswordToken: func(ctx context.Context, baseURL, username, password string) (components.OAuthSessionPayload, error) {
			sess, err := New(Config{BaseURL: baseURL}).ExchangePasswordToken(ctx, username, password)
			if err != nil {
				return components.OAuthSessionPayload{}, err
			}
			return components.OAuthSessionPayload{
				AccessToken:  sess.AccessToken,
				RefreshToken: sess.RefreshToken,
				ExpiresAt:    sess.ExpiresAt,
			}, nil
		},
		RefreshOAuthToken: func(ctx context.Context, baseURL, refreshToken string) (components.OAuthSessionPayload, error) {
			sess, err := New(Config{BaseURL: baseURL}).RefreshOAuthToken(ctx, refreshToken)
			if err != nil {
				return components.OAuthSessionPayload{}, err
			}
			return components.OAuthSessionPayload{
				AccessToken:  sess.AccessToken,
				RefreshToken: sess.RefreshToken,
				ExpiresAt:    sess.ExpiresAt,
			}, nil
		},
	})
}

func New(cfg Config) *Client {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	return &Client{
		cfg:  cfg,
		http: &http.Client{Timeout: 20 * time.Second},
	}
}

func (c *Client) ID() string     { return c.cfg.ID }
func (c *Client) Kind() components.Kind { return components.KindCodeHost }
func (c *Client) Driver() string { return "gitlab" }
func (c *Client) Name() string   { return c.cfg.Name }

func (c *Client) Health(ctx context.Context) components.Status {
	user, err := c.TestConnection(ctx)
	now := time.Now().UTC()
	if err != nil {
		return components.Status{
			ID:        c.cfg.ID,
			Kind:      components.KindCodeHost,
			Driver:    "gitlab",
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
		Driver:    "gitlab",
		Name:      c.cfg.Name,
		Enabled:   true,
		State:     components.HealthReady,
		Detail:    fmt.Sprintf("已连接 GitLab (%s)", user),
		CheckedAt: now,
	}
}

// TestConnection verifies credentials against GET /api/v4/user.
func (c *Client) TestConnection(ctx context.Context) (string, error) {
	var resp struct {
		Username string `json:"username"`
		Name     string `json:"name"`
	}
	if err := c.getJSON(ctx, "/api/v4/user", nil, &resp); err != nil {
		return "", err
	}
	if resp.Username != "" {
		return resp.Username, nil
	}
	if resp.Name != "" {
		return resp.Name, nil
	}
	return "authenticated", nil
}

func (c *Client) listProjectsPaged(ctx context.Context, search string, limit int, membershipOnly bool) ([]Project, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	trimmedSearch := strings.TrimSpace(search)
	out := make([]Project, 0, min(limit, 100))
	seen := make(map[string]bool, min(limit, 100))
	for page := 1; len(out) < limit && page <= 10; page++ {
		remaining := limit - len(out)
		perPage := 100
		if remaining < perPage {
			perPage = remaining
		}
		q := url.Values{}
		if membershipOnly {
			q.Set("membership", "true")
		}
		q.Set("simple", "true")
		q.Set("order_by", "last_activity_at")
		q.Set("per_page", fmt.Sprintf("%d", perPage))
		q.Set("page", fmt.Sprintf("%d", page))
		if trimmedSearch != "" {
			q.Set("search", trimmedSearch)
		}
		var pageItems []Project
		if err := c.getJSON(ctx, "/api/v4/projects", q, &pageItems); err != nil {
			if page == 1 {
				return nil, err
			}
			break
		}
		for _, p := range pageItems {
			key := strings.ToLower(strings.TrimSpace(p.PathWithNamespace))
			if key == "" {
				key = fmt.Sprintf("id:%d", p.ID)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, p)
			if len(out) >= limit {
				break
			}
		}
		if len(pageItems) < perPage {
			break
		}
	}
	return out, nil
}

// ListProjects 分页拉取当前账号可见的 GitLab 项目列表。
// 优先带 membership=true 聚焦本人参与项目；当带关键词搜索无命中时，自动回退不限 membership，
// 以便发现有只读权限的同组或内部可见仓库。
func (c *Client) ListProjects(ctx context.Context, search string, limit int) ([]Project, error) {
	out, err := c.listProjectsPaged(ctx, search, limit, true)
	if err != nil {
		return nil, err
	}
	// Fallback without membership=true when searching for visible group/internal repos.
	if len(out) == 0 && strings.TrimSpace(search) != "" {
		if fallback, ferr := c.listProjectsPaged(ctx, search, limit, false); ferr == nil && len(fallback) > 0 {
			return fallback, nil
		}
	}
	return out, nil
}


// ListMergeRequests implements components.CodeHost with default scope.
func (c *Client) ListMergeRequests(ctx context.Context, project, state string) ([]components.MergeRequest, error) {
	return c.QueryMergeRequests(ctx, project, "all", state, "", 20)
}

// resolveProjectIdentifier 将多种形式的 GitLab 项目输入归一化为可供 API PathEscape 使用的标识：
//   - HTTPS/SSH URL（如 https://gitlab.example.com/group/repo.git 或带 /-/tree/... 后缀）-> "group/repo"
//   - 已包含命名空间的路径（"group/repo"）或纯数字项目 ID -> 原样返回
//   - 裸短仓库名（如 "web-app"）-> 先查 membership 项目再回退全量可见项目，按末段路径或项目名精确匹配。
func (c *Client) resolveProjectIdentifier(ctx context.Context, raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// SSH URL: git@host:group/repo.git
	if strings.HasPrefix(s, "git@") {
		if idx := strings.Index(s, ":"); idx >= 0 {
			s = strings.TrimSpace(s[idx+1:])
		}
	} else if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			s = strings.TrimPrefix(u.Path, "/")
		}
	}
	if cut := strings.Index(s, "/-/"); cut >= 0 {
		s = s[:cut]
	}
	s = strings.Trim(strings.TrimSuffix(s, ".git"), "/")
	if s == "" {
		return ""
	}
	if strings.Contains(s, "/") {
		return s
	}
	allDigits := true
	for _, r := range s {
		if r < '0' || r > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return s
	}

	matchFrom := func(projects []Project) string {
		for _, p := range projects {
			pwn := strings.TrimSpace(p.PathWithNamespace)
			if pwn == "" {
				continue
			}
			if strings.EqualFold(path.Base(pwn), s) || strings.EqualFold(strings.TrimSpace(p.Name), s) {
				return pwn
			}
		}
		if len(projects) == 1 && strings.TrimSpace(projects[0].PathWithNamespace) != "" {
			return strings.TrimSpace(projects[0].PathWithNamespace)
		}
		return ""
	}

	if projects, err := c.ListProjects(ctx, s, 20); err == nil {
		if hit := matchFrom(projects); hit != "" {
			return hit
		}
	}
	// Fallback without membership=true for visible group/internal repos
	q := url.Values{}
	q.Set("simple", "true")
	q.Set("search", s)
	q.Set("per_page", "20")
	var allProjects []Project
	if err := c.getJSON(ctx, "/api/v4/projects", q, &allProjects); err == nil {
		if hit := matchFrom(allProjects); hit != "" {
			return hit
		}
	}
	return s
}

// QueryMergeRequests queries merge requests globally or for a specific project path/ID.
func (c *Client) QueryMergeRequests(ctx context.Context, project, scope, state, search string, limit int) ([]components.MergeRequest, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	q := url.Values{}
	if scope != "" {
		q.Set("scope", scope) // "assigned_to_me" | "created_by_me" | "all"
	}
	if state != "" && state != "all" {
		q.Set("state", state) // "opened" | "merged" | "closed"
	}
	if s := strings.TrimSpace(search); s != "" {
		q.Set("search", s)
	}
	q.Set("order_by", "updated_at")
	q.Set("per_page", fmt.Sprintf("%d", limit))

	endpoint := "/api/v4/merge_requests"
	if p := c.resolveProjectIdentifier(ctx, project); p != "" {
		endpoint = "/api/v4/projects/" + url.PathEscape(p) + "/merge_requests"
	}

	var raw []struct {
		IID          int    `json:"iid"`
		Title        string `json:"title"`
		State        string `json:"state"`
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
		WebURL       string `json:"web_url"`
		UpdatedAt    string `json:"updated_at"`
		Author       struct {
			Username string `json:"username"`
			Name     string `json:"name"`
		} `json:"author"`
		References struct {
			Full string `json:"full"`
		} `json:"references"`
	}
	if err := c.getJSON(ctx, endpoint, q, &raw); err != nil {
		return nil, err
	}

	out := make([]components.MergeRequest, 0, len(raw))
	for _, mr := range raw {
		id := mr.References.Full
		if id == "" {
			if project != "" {
				id = fmt.Sprintf("%s!%d", project, mr.IID)
			} else {
				id = fmt.Sprintf("!%d", mr.IID)
			}
		}
		out = append(out, components.MergeRequest{
			ID:             id,
			Title:          mr.Title,
			State:          mr.State,
			SourceBranch:   mr.SourceBranch,
			TargetBranch:   mr.TargetBranch,
			WebURL:         mr.WebURL,
			UpdatedAt:      mr.UpdatedAt,
			AuthorUsername: mr.Author.Username,
			AuthorName:     mr.Author.Name,
		})
	}
	return out, nil
}


// ListRemoteCommits 读取远端指定分支的提交列表；
// 若目标分支在 MR 合并后已被删除（导致 repository/commits 报错），自动回退按 source_branch 检索
// 最近已合并（state=merged）的 MR 并汇总其 commits（按 SHA 去重），避免已归档任务丢失代码证据。
func (c *Client) ListRemoteCommits(ctx context.Context, project, branch string, authors []string) ([]components.RemoteCommit, error) {
	resolved := c.resolveProjectIdentifier(ctx, project)
	projEsc := url.PathEscape(resolved)
	if projEsc == "" {
		return nil, fmt.Errorf("GitLab 项目路径或 ID 不能为空")
	}

	q := url.Values{}
	if b := strings.TrimSpace(branch); b != "" {
		q.Set("ref_name", b)
	}
	q.Set("per_page", "50")

	type glCommit struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		AuthorName  string `json:"author_name"`
		AuthorEmail string `json:"author_email"`
		CommittedAt string `json:"committed_date"`
		WebURL      string `json:"web_url"`
	}

	var rawCommits []glCommit
	err := c.getJSON(ctx, "/api/v4/projects/"+projEsc+"/repository/commits", q, &rawCommits)
	if err != nil && strings.TrimSpace(branch) != "" {
		// 回退策略：分支可能在合并后已删除，转查该 source_branch 对应的已合并 MR 提交记录并按 SHA 去重。
		mrQ := url.Values{}
		mrQ.Set("source_branch", strings.TrimSpace(branch))
		mrQ.Set("state", "merged")
		mrQ.Set("per_page", "5")
		var mrs []struct {
			IID int `json:"iid"`
		}
		if mrErr := c.getJSON(ctx, "/api/v4/projects/"+projEsc+"/merge_requests", mrQ, &mrs); mrErr == nil && len(mrs) > 0 {
			seen := map[string]bool{}
			for _, mr := range mrs {
				var mrCommits []glCommit
				if cmErr := c.getJSON(ctx, fmt.Sprintf("/api/v4/projects/%s/merge_requests/%d/commits", projEsc, mr.IID), nil, &mrCommits); cmErr == nil {
					for _, cm := range mrCommits {
						if !seen[cm.ID] {
							seen[cm.ID] = true
							rawCommits = append(rawCommits, cm)
						}
					}
				}
			}
			err = nil
		}
	}
	if err != nil {
		return nil, err
	}

	aliases := normalizeAliases(authors)
	out := make([]components.RemoteCommit, 0, len(rawCommits))
	for _, cm := range rawCommits {
		if len(aliases) > 0 && !matchesAuthor(cm.AuthorName, cm.AuthorEmail, aliases) {
			continue
		}
		out = append(out, components.RemoteCommit{
			SHA:         cm.ID,
			Title:       cm.Title,
			Author:      cm.AuthorName,
			AuthorEmail: strings.TrimSpace(cm.AuthorEmail),
			CommittedAt: cm.CommittedAt,
			WebURL:      cm.WebURL,
		})
	}
	return out, nil
}

// ListMergeRequestCommits 实现 components.MergeRequestCommitLister，
// 直接按项目与 MR IID 拉取该 MR 引入的精确提交列表。
func (c *Client) ListMergeRequestCommits(ctx context.Context, project string, iid int) ([]components.RemoteCommit, error) {
	if iid <= 0 {
		return nil, nil
	}
	resolved := c.resolveProjectIdentifier(ctx, project)
	projEsc := url.PathEscape(resolved)
	if projEsc == "" {
		return nil, fmt.Errorf("GitLab 项目路径或 ID 不能为空")
	}
	var raw []struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		AuthorName  string `json:"author_name"`
		AuthorEmail string `json:"author_email"`
		CommittedAt string `json:"committed_date"`
		WebURL      string `json:"web_url"`
	}
	q := url.Values{}
	q.Set("per_page", "50")
	if err := c.getJSON(ctx, fmt.Sprintf("/api/v4/projects/%s/merge_requests/%d/commits", projEsc, iid), q, &raw); err != nil {
		return nil, err
	}
	out := make([]components.RemoteCommit, 0, len(raw))
	for _, cm := range raw {
		out = append(out, components.RemoteCommit{
			SHA:         cm.ID,
			Title:       strings.TrimSpace(cm.Title),
			Author:      strings.TrimSpace(cm.AuthorName),
			AuthorEmail: strings.TrimSpace(cm.AuthorEmail),
			CommittedAt: cm.CommittedAt,
			WebURL:      cm.WebURL,
		})
	}
	return out, nil
}

// CompareBranchCommits 调用 GitLab repository/compare（straight=false 三点比较），
// 仅返回 toRef 相对 fromRef 的独占提交，排除基准分支自身演进的历史提交。
func (c *Client) CompareBranchCommits(ctx context.Context, project, fromRef, toRef string) ([]components.RemoteCommit, error) {
	from := strings.TrimSpace(fromRef)
	to := strings.TrimSpace(toRef)
	if from == "" || to == "" || from == to {
		return nil, nil
	}
	resolved := c.resolveProjectIdentifier(ctx, project)
	projEsc := url.PathEscape(resolved)
	if projEsc == "" {
		return nil, fmt.Errorf("GitLab 项目路径或 ID 不能为空")
	}
	q := url.Values{}
	q.Set("from", from)
	q.Set("to", to)
	q.Set("straight", "false")
	var resp struct {
		Commits []struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			AuthorName  string `json:"author_name"`
			AuthorEmail string `json:"author_email"`
			CommittedAt string `json:"committed_date"`
			WebURL      string `json:"web_url"`
		} `json:"commits"`
	}
	if err := c.getJSON(ctx, "/api/v4/projects/"+projEsc+"/repository/compare", q, &resp); err != nil {
		return nil, err
	}
	out := make([]components.RemoteCommit, 0, len(resp.Commits))
	for _, cm := range resp.Commits {
		out = append(out, components.RemoteCommit{
			SHA:         cm.ID,
			Title:       strings.TrimSpace(cm.Title),
			Author:      strings.TrimSpace(cm.AuthorName),
			AuthorEmail: strings.TrimSpace(cm.AuthorEmail),
			CommittedAt: cm.CommittedAt,
			WebURL:      cm.WebURL,
		})
	}
	return out, nil
}


// ExchangePasswordToken 通过 POST /oauth/token（grant_type=password）用账号密码换取
// OAuth2 access_token / refresh_token；原始密码仅在本次请求中传递，由 L1 仅加密落盘返回后的令牌对。
func (c *Client) ExchangePasswordToken(ctx context.Context, username, password string) (OAuthSession, error) {
	form := url.Values{}
	form.Set("grant_type", "password")
	form.Set("username", strings.TrimSpace(username))
	form.Set("password", password)
	return c.postOAuthToken(ctx, form, "")
}

// RefreshOAuthToken 使用 refresh_token 静默续期 OAuth2 会话；
// 若上游未轮换返回新的 refresh_token，则保留原 fallbackRefresh 防止续期后丢失刷新凭据。
func (c *Client) RefreshOAuthToken(ctx context.Context, refreshToken string) (OAuthSession, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	return c.postOAuthToken(ctx, form, refreshToken)
}

func (c *Client) postOAuthToken(ctx context.Context, form url.Values, fallbackRefresh string) (OAuthSession, error) {
	if c.cfg.BaseURL == "" {
		return OAuthSession{}, fmt.Errorf("GitLab base_url 未配置")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return OAuthSession{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return OAuthSession{}, fmt.Errorf("GitLab OAuth 登录请求失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return OAuthSession{}, err
	}
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return OAuthSession{}, fmt.Errorf("GitLab OAuth2 密码登录失败 (HTTP %d)：请检查用户名密码；若账号开启 2FA 或实例禁用密码授权，请改用 Personal Access Token (PAT)", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return OAuthSession{}, fmt.Errorf("GitLab OAuth2 端点返回错误 (HTTP %d)", resp.StatusCode)
	}

	var parsed struct {
		AccessToken  string  `json:"access_token"`
		RefreshToken string  `json:"refresh_token"`
		ExpiresIn    float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || strings.TrimSpace(parsed.AccessToken) == "" {
		return OAuthSession{}, fmt.Errorf("GitLab 未返回有效的 OAuth2 access_token，请确认该实例支持 /oauth/token 或改用 PAT")
	}
	refresh := strings.TrimSpace(parsed.RefreshToken)
	if refresh == "" {
		refresh = fallbackRefresh
	}
	var expiresAt int64
	if parsed.ExpiresIn > 0 {
		expiresAt = time.Now().Unix() + int64(parsed.ExpiresIn)
	}
	return OAuthSession{
		AccessToken:  parsed.AccessToken,
		RefreshToken: refresh,
		ExpiresAt:    expiresAt,
	}, nil
}

func (c *Client) getJSON(ctx context.Context, apiPath string, query url.Values, dst any) error {
	if c.cfg.BaseURL == "" {
		return fmt.Errorf("GitLab base_url 未配置")
	}
	u := c.cfg.BaseURL + apiPath
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if c.cfg.Secret != "" {
		if strings.EqualFold(c.cfg.AuthType, "oauth_password") {
			req.Header.Set("Authorization", "Bearer "+c.cfg.Secret)
		} else {
			req.Header.Set("PRIVATE-TOKEN", c.cfg.Secret)
		}
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("GitLab 网络请求失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("GitLab 认证失败 (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("GitLab 返回错误 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("解析 GitLab 响应失败: %w", err)
	}
	return nil
}

type BranchInfo = components.CodeHostBranch

// GetCurrentUser resolves the authenticated GitLab user identity for this connection's token.
func (c *Client) GetCurrentUser(ctx context.Context) (components.CodeHostUser, error) {
	var raw struct {
		Username    string `json:"username"`
		Name        string `json:"name"`
		Email       string `json:"email"`
		PublicEmail string `json:"public_email"`
	}
	if err := c.getJSON(ctx, "/api/v4/user", nil, &raw); err != nil {
		return components.CodeHostUser{}, err
	}
	email := strings.TrimSpace(raw.Email)
	if email == "" {
		email = strings.TrimSpace(raw.PublicEmail)
	}
	return components.CodeHostUser{
		Username: strings.TrimSpace(raw.Username),
		Name:     strings.TrimSpace(raw.Name),
		Email:    email,
	}, nil
}

type BranchQueryOptions = components.BranchQueryOptions

// ListBranches returns up to limit branches sorted by most recently updated first.
func (c *Client) ListBranches(ctx context.Context, project string, limit int) ([]BranchInfo, error) {
	return c.QueryBranches(ctx, project, BranchQueryOptions{
		Limit: limit,
		Sort:  "updated_desc",
	})
}

// QueryBranches fetches GitLab branches with configurable limit (paginated when > 100),
// sort order ("updated_desc" or "name_asc"), and optional server-side fuzzy search.
func (c *Client) QueryBranches(ctx context.Context, project string, opts BranchQueryOptions) ([]BranchInfo, error) {
	project = c.resolveProjectIdentifier(ctx, project)
	if project == "" {
		return nil, fmt.Errorf("GitLab 项目路径不能为空")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	sortMode := strings.ToLower(strings.TrimSpace(opts.Sort))
	if sortMode != "name_asc" {
		sortMode = "updated_desc"
	}
	search := strings.TrimSpace(opts.Search)

	type rawBranch struct {
		Name    string `json:"name"`
		Default bool   `json:"default"`
		Commit  struct {
			ID             string `json:"id"`
			Title          string `json:"title"`
			CommittedDate  string `json:"committed_date"`
			AuthorName     string `json:"author_name"`
			AuthorEmail    string `json:"author_email"`
			CommitterName  string `json:"committer_name"`
			CommitterEmail string `json:"committer_email"`
		} `json:"commit"`
	}

	apiPath := fmt.Sprintf("/api/v4/projects/%s/repository/branches", url.PathEscape(project))
	out := make([]BranchInfo, 0, min(limit, 100))
	seen := make(map[string]bool, min(limit, 100))
	for page := 1; len(out) < limit && page <= 10; page++ {
		remaining := limit - len(out)
		perPage := 100
		if remaining < perPage {
			perPage = remaining
		}
		q := url.Values{}
		q.Set("per_page", fmt.Sprintf("%d", perPage))
		q.Set("page", fmt.Sprintf("%d", page))
		if sortMode == "updated_desc" {
			q.Set("sort", "updated_desc")
		}
		if search != "" {
			q.Set("search", search)
		}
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
			seen[b.Name] = true
			out = append(out, BranchInfo{
				Name:           b.Name,
				Default:        b.Default,
				CommitSHA:      b.Commit.ID,
				CommitDate:     b.Commit.CommittedDate,
				CommitSubject:  b.Commit.Title,
				AuthorName:     strings.TrimSpace(b.Commit.AuthorName),
				AuthorEmail:    strings.TrimSpace(b.Commit.AuthorEmail),
				CommitterName:  strings.TrimSpace(b.Commit.CommitterName),
				CommitterEmail: strings.TrimSpace(b.Commit.CommitterEmail),
			})
			if len(out) >= limit {
				break
			}
		}
		if len(raw) < perPage {
			break
		}
	}

	if sortMode == "name_asc" {
		sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	} else {
		sort.SliceStable(out, func(i, j int) bool {
			ti, ei := time.Parse(time.RFC3339, out[i].CommitDate)
			tj, ej := time.Parse(time.RFC3339, out[j].CommitDate)
			if ei == nil && ej == nil {
				if !ti.Equal(tj) {
					return ti.After(tj)
				}
			} else if out[i].CommitDate != out[j].CommitDate {
				return out[i].CommitDate > out[j].CommitDate
			}
			return out[i].Name < out[j].Name
		})
	}
	return out, nil
}


// CreateBranch creates a new remote branch directly on GitLab via REST API v4.
func (c *Client) CreateBranch(ctx context.Context, project, newBranch, baseRef string) (BranchInfo, error) {
	project = strings.TrimSpace(project)
	newBranch = strings.TrimSpace(newBranch)
	baseRef = strings.TrimSpace(baseRef)
	if project == "" || newBranch == "" || baseRef == "" {
		return BranchInfo{}, fmt.Errorf("项目路径、新分支名与基准分支不能为空")
	}
	var resp struct {
		Name    string `json:"name"`
		Default bool   `json:"default"`
		Commit  struct {
			ID            string `json:"id"`
			Title         string `json:"title"`
			CommittedDate string `json:"committed_date"`
		} `json:"commit"`
	}
	path := fmt.Sprintf("/api/v4/projects/%s/repository/branches", url.PathEscape(project))
	if err := c.postJSON(ctx, path, map[string]string{
		"branch": newBranch,
		"ref":    baseRef,
	}, &resp); err != nil {
		return BranchInfo{}, err
	}
	return BranchInfo{
		Name:          resp.Name,
		Default:       resp.Default,
		CommitSHA:     resp.Commit.ID,
		CommitDate:    resp.Commit.CommittedDate,
		CommitSubject: resp.Commit.Title,
	}, nil
}

func (c *Client) postJSON(ctx context.Context, apiPath string, payload any, dst any) error {
	if c.cfg.BaseURL == "" {
		return fmt.Errorf("GitLab base_url 未配置")
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+apiPath, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.cfg.Secret != "" {
		if strings.EqualFold(c.cfg.AuthType, "oauth_password") {
			req.Header.Set("Authorization", "Bearer "+c.cfg.Secret)
		} else {
			req.Header.Set("PRIVATE-TOKEN", c.cfg.Secret)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("GitLab 网络请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("GitLab 认证或权限失败 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("GitLab 返回错误 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if dst != nil && len(body) > 0 {
		if err := json.Unmarshal(body, dst); err != nil {
			return fmt.Errorf("解析 GitLab 响应失败: %w", err)
		}
	}
	return nil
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

func matchesAuthor(name, email string, aliases []string) bool {
	ln := strings.ToLower(strings.TrimSpace(name))
	le := strings.ToLower(strings.TrimSpace(email))
	for _, a := range aliases {
		if ln == a || le == a || strings.Contains(le, a) {
			return true
		}
	}
	return false
}


// ListMergeRequestsByBranch lists all GitLab MRs (opened/merged/closed) whose
// source_branch matches branchName for the given project (supports short name,
// group/project path, or full URL).
func (c *Client) ListMergeRequestsByBranch(ctx context.Context, project, branchName string) ([]components.MergeRequest, error) {
	br := strings.TrimSpace(branchName)
	if br == "" {
		return nil, nil
	}
	q := url.Values{}
	q.Set("source_branch", br)
	q.Set("state", "all")
	q.Set("order_by", "updated_at")
	q.Set("per_page", "20")

	resolved := c.resolveProjectIdentifier(ctx, project)
	endpoint := "/api/v4/merge_requests"
	if resolved != "" {
		endpoint = "/api/v4/projects/" + url.PathEscape(resolved) + "/merge_requests"
	} else {
		q.Set("scope", "all")
	}

	var raw []struct {
		IID          int    `json:"iid"`
		Title        string `json:"title"`
		State        string `json:"state"`
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
		WebURL       string `json:"web_url"`
		Author       struct {
			Username string `json:"username"`
			Name     string `json:"name"`
		} `json:"author"`
		References struct {
			Full string `json:"full"`
		} `json:"references"`
	}
	if err := c.getJSON(ctx, endpoint, q, &raw); err != nil {
		return nil, err
	}
	out := make([]components.MergeRequest, 0, len(raw))
	for _, mr := range raw {
		id := mr.References.Full
		if id == "" {
			if resolved != "" {
				id = fmt.Sprintf("%s!%d", resolved, mr.IID)
			} else {
				id = fmt.Sprintf("!%d", mr.IID)
			}
		}
		out = append(out, components.MergeRequest{
			ID:             id,
			Title:          mr.Title,
			State:          mr.State,
			SourceBranch:   mr.SourceBranch,
			TargetBranch:   mr.TargetBranch,
			WebURL:         mr.WebURL,
			AuthorUsername: strings.TrimSpace(mr.Author.Username),
			AuthorName:     strings.TrimSpace(mr.Author.Name),
		})
	}
	return out, nil
}

// GetMergeRequestByKeyOrURL fetches a single GitLab MR by its remote_key
// (e.g. "acme/web-app!123") or web_url (".../acme/web-app/-/merge_requests/123").
func (c *Client) GetMergeRequestByKeyOrURL(ctx context.Context, remoteKey, webURL string) (*components.MergeRequest, error) {
	proj, iid := parseGitLabMRRef(remoteKey, webURL)
	if proj == "" || iid == "" {
		return nil, fmt.Errorf("无法解析 GitLab MR 项目与编号 (%q)", remoteKey)
	}
	resolved := c.resolveProjectIdentifier(ctx, proj)
	if resolved == "" {
		resolved = proj
	}
	var raw struct {
		IID          int    `json:"iid"`
		Title        string `json:"title"`
		State        string `json:"state"`
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
		WebURL       string `json:"web_url"`
		References   struct {
			Full string `json:"full"`
		} `json:"references"`
	}
	endpoint := fmt.Sprintf("/api/v4/projects/%s/merge_requests/%s", url.PathEscape(resolved), url.PathEscape(iid))
	if err := c.getJSON(ctx, endpoint, nil, &raw); err != nil {
		return nil, err
	}
	id := raw.References.Full
	if id == "" {
		id = fmt.Sprintf("%s!%d", resolved, raw.IID)
	}
	return &components.MergeRequest{
		ID:           id,
		Title:        raw.Title,
		State:        raw.State,
		SourceBranch: raw.SourceBranch,
		TargetBranch: raw.TargetBranch,
		WebURL:       raw.WebURL,
	}, nil
}

func parseGitLabMRRef(remoteKey, webURL string) (project, iid string) {
	if u := strings.TrimSpace(webURL); u != "" {
		if parsed, err := url.Parse(u); err == nil {
			p := strings.Trim(parsed.Path, "/")
			if idx := strings.Index(p, "/-/merge_requests/"); idx > 0 {
				proj := p[:idx]
				rest := p[idx+len("/-/merge_requests/"):]
				if slash := strings.Index(rest, "/"); slash > 0 {
					rest = rest[:slash]
				}
				if proj != "" && rest != "" {
					return proj, rest
				}
			}
		}
	}
	k := strings.TrimSpace(remoteKey)
	if idx := strings.LastIndex(k, "!"); idx > 0 {
		return strings.TrimSpace(k[:idx]), strings.TrimSpace(k[idx+1:])
	}
	return "", ""
}

type TreeEntry = components.CodeHostTreeEntry

func (c *Client) ListTree(ctx context.Context, project, ref, dirPath string) ([]TreeEntry, error) {
	projID := c.resolveProjectIdentifier(ctx, project)
	if projID == "" {
		return nil, fmt.Errorf("未指定 GitLab 仓库路径")
	}
	cleanDir := strings.Trim(strings.TrimSpace(dirPath), "/")
	out := make([]TreeEntry, 0, 64)
	for page := 1; page <= 5; page++ {
		q := url.Values{}
		q.Set("per_page", "100")
		q.Set("page", fmt.Sprintf("%d", page))
		if strings.TrimSpace(ref) != "" {
			q.Set("ref", strings.TrimSpace(ref))
		}
		if cleanDir != "" {
			q.Set("path", cleanDir)
		}
		var raw []struct {
			Name string `json:"name"`
			Path string `json:"path"`
			Type string `json:"type"`
			Mode string `json:"mode"`
		}
		apiPath := "/api/v4/projects/" + url.PathEscape(projID) + "/repository/tree"
		if err := c.getJSON(ctx, apiPath, q, &raw); err != nil {
			return nil, err
		}
		for _, item := range raw {
			typ := "file"
			if item.Type == "tree" {
				typ = "dir"
			}
			out = append(out, TreeEntry{
				Name: item.Name,
				Path: item.Path,
				Type: typ,
				Mode: item.Mode,
			})
		}
		if len(raw) < 100 {
			break
		}
	}
	return out, nil
}

// GetFileRaw 通过 GitLab /repository/files/{path}/raw 拉取文件原始字节流，
// 使用 maxBytes+1 有界读取并在超限时返回 truncated=true，避免大文件耗尽内存。
func (c *Client) GetFileRaw(ctx context.Context, project, ref, filePath string, maxBytes int64) ([]byte, bool, error) {
	if c.cfg.BaseURL == "" {
		return nil, false, fmt.Errorf("GitLab base_url 未配置")
	}
	projID := c.resolveProjectIdentifier(ctx, project)
	if projID == "" {
		return nil, false, fmt.Errorf("未指定 GitLab 仓库路径")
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
	u := c.cfg.BaseURL + "/api/v4/projects/" + url.PathEscape(projID) + "/repository/files/" + url.PathEscape(cleanFile) + "/raw"
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, err
	}
	if c.cfg.Secret != "" {
		if strings.EqualFold(c.cfg.AuthType, "oauth_password") {
			req.Header.Set("Authorization", "Bearer "+c.cfg.Secret)
		} else {
			req.Header.Set("PRIVATE-TOKEN", c.cfg.Secret)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("GitLab 读取文件网络失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, false, fmt.Errorf("GitLab 认证或权限失败 (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, fmt.Errorf("远端文件不存在: %s", cleanFile)
	}
	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, false, fmt.Errorf("GitLab 读取文件失败 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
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
