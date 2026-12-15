// Package confluence implements the L2 WikiProvider driver for Confluence
// Server / Data Center (REST API v1) using HTTP Basic Auth or Personal Access Token.
package confluence

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
)

const DriverName = "confluence"

func init() {
	components.RegisterWikiDriver(components.WikiDriverSpec{
		Driver:             DriverName,
		SupportedAuthTypes: []string{"basic", "pat"},
		DefaultAuthType:    "basic",
		NormalizeBaseURL:   normalizeBaseURL,
		NewClient:          func(cfg components.DriverConfig) components.WikiProvider { return New(cfg) },
	})
}

func normalizeBaseURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if idx := strings.Index(u, "/rest/api"); idx > 0 {
		u = strings.TrimRight(u[:idx], "/")
	}
	return u
}

type Client struct {
	cfg        components.DriverConfig
	httpClient *http.Client
}

func New(cfg components.DriverConfig) *Client {
	cfg.BaseURL = normalizeBaseURL(cfg.BaseURL)
	if strings.TrimSpace(cfg.AuthType) == "" {
		cfg.AuthType = "basic"
	}
	return &Client{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

func (c *Client) ID() string            { return c.cfg.ID }
func (c *Client) Kind() components.Kind { return components.KindWikiProvider }
func (c *Client) Driver() string        { return DriverName }
func (c *Client) Name() string          { return c.cfg.Name }

func (c *Client) Health(ctx context.Context) components.Status {
	st := components.Status{
		ID:        c.cfg.ID,
		Kind:      components.KindWikiProvider,
		Driver:    DriverName,
		Name:      c.cfg.Name,
		Enabled:   true,
		CheckedAt: time.Now().UTC(),
	}
	ident, err := c.TestConnection(ctx)
	if err != nil {
		st.State = components.HealthDegraded
		st.Detail = err.Error()
		return st
	}
	st.State = components.HealthReady
	st.Detail = ident
	return st
}

func (c *Client) doRequest(ctx context.Context, method, pathAndQuery string, body any) ([]byte, int, error) {
	if c.cfg.BaseURL == "" {
		return nil, 0, errors.New("Confluence BaseURL 不能为空")
	}
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	reqURL := c.cfg.BaseURL + pathAndQuery
	req, err := http.NewRequestWithContext(ctx, method, reqURL, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	if strings.EqualFold(c.cfg.AuthType, "basic") {
		if c.cfg.Username == "" || c.cfg.Secret == "" {
			return nil, 0, errors.New("Confluence Basic Auth 需填写账号与密码")
		}
		cred := base64.StdEncoding.EncodeToString([]byte(c.cfg.Username + ":" + c.cfg.Secret))
		req.Header.Set("Authorization", "Basic "+cred)
	} else {
		if c.cfg.Secret == "" {
			return nil, 0, errors.New("Confluence PAT 不能为空")
		}
		req.Header.Set("Authorization", "Bearer "+c.cfg.Secret)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("请求 Confluence 失败: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(data))
		var errPayload struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &errPayload) == nil && strings.TrimSpace(errPayload.Message) != "" {
			msg = strings.TrimSpace(errPayload.Message)
		}
		if len(msg) > 280 {
			msg = msg[:280] + "..."
		}
		return data, resp.StatusCode, fmt.Errorf("Confluence HTTP %d: %s", resp.StatusCode, msg)
	}
	return data, resp.StatusCode, nil
}

func (c *Client) TestConnection(ctx context.Context) (string, error) {
	data, _, err := c.doRequest(ctx, http.MethodGet, "/rest/api/user/current", nil)
	if err == nil {
		var u struct {
			Username    string `json:"username"`
			DisplayName string `json:"displayName"`
			Type        string `json:"type"`
		}
		if json.Unmarshal(data, &u) == nil && (u.Username != "" || u.DisplayName != "") {
			if strings.EqualFold(u.Type, "anonymous") {
				return "", errors.New("Confluence 认证失败：当前返回匿名会话，请检查账号密码或 PAT")
			}
			if u.DisplayName != "" && u.Username != "" {
				return fmt.Sprintf("已连接 Confluence（%s / %s）", u.DisplayName, u.Username), nil
			}
			if u.DisplayName != "" {
				return fmt.Sprintf("已连接 Confluence（%s）", u.DisplayName), nil
			}
			return fmt.Sprintf("已连接 Confluence（%s）", u.Username), nil
		}
	}
	// Fallback to /rest/api/space?limit=1 for older Confluence Server versions
	spData, _, spErr := c.doRequest(ctx, http.MethodGet, "/rest/api/space?limit=1", nil)
	if spErr != nil {
		if err != nil {
			return "", err
		}
		return "", spErr
	}
	var spResp struct {
		Results []struct {
			Key  string `json:"key"`
			Name string `json:"name"`
		} `json:"results"`
	}
	if err := json.Unmarshal(spData, &spResp); err != nil {
		return "", fmt.Errorf("Confluence 返回非 JSON 响应（可能被 SSO/登录页拦截）: %w", err)
	}
	if len(spResp.Results) > 0 {
		return fmt.Sprintf("已连接 Confluence（可见空间示例：%s / %s）", spResp.Results[0].Key, spResp.Results[0].Name), nil
	}
	return "已连接 Confluence", nil
}

func (c *Client) ListSpaces(ctx context.Context, limit int) ([]components.WikiSpace, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	out := make([]components.WikiSpace, 0, 32)
	start := 0
	pageSize := 50
	for len(out) < limit {
		if rem := limit - len(out); rem < pageSize {
			pageSize = rem
		}
		q := fmt.Sprintf("/rest/api/space?limit=%d&start=%d&expand=homepage", pageSize, start)
		data, _, err := c.doRequest(ctx, http.MethodGet, q, nil)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Results []struct {
				ID       json.RawMessage `json:"id"`
				Key      string          `json:"key"`
				Name     string          `json:"name"`
				Type     string          `json:"type"`
				Homepage struct {
					ID string `json:"id"`
				} `json:"homepage"`
				Links struct {
					WebUI string `json:"webui"`
				} `json:"_links"`
			} `json:"results"`
			Size  int `json:"size"`
			Links struct {
				Next string `json:"next"`
			} `json:"_links"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, fmt.Errorf("解析 Confluence 空间列表失败: %w", err)
		}
		for _, r := range resp.Results {
			idStr := strings.Trim(strings.TrimSpace(string(r.ID)), `"`)
			out = append(out, components.WikiSpace{
				ID:         idStr,
				Key:        strings.TrimSpace(r.Key),
				Name:       strings.TrimSpace(r.Name),
				Type:       strings.TrimSpace(r.Type),
				HomepageID: strings.TrimSpace(r.Homepage.ID),
				WebURL:     c.resolveWebURL(r.Links.WebUI),
			})
		}
		if resp.Size == 0 || len(resp.Results) == 0 || strings.TrimSpace(resp.Links.Next) == "" {
			break
		}
		start += len(resp.Results)
	}
	return out, nil
}

func escapeCQLString(raw string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return r.Replace(strings.TrimSpace(raw))
}

func (c *Client) SearchPages(ctx context.Context, query, spaceKey string, limit int) ([]components.WikiPageSummary, error) {
	qText := strings.TrimSpace(query)
	if qText == "" {
		return []components.WikiPageSummary{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	esc := escapeCQLString(qText)
	cql := fmt.Sprintf(`type = "page" AND (title ~ "%s" OR text ~ "%s")`, esc, esc)
	if sk := strings.TrimSpace(spaceKey); sk != "" {
		cql = fmt.Sprintf(`space = "%s" AND %s`, escapeCQLString(sk), cql)
	}
	endpoint := "/rest/api/content/search?limit=" + strconv.Itoa(limit) +
		"&expand=space,version&cql=" + url.QueryEscape(cql)
	data, _, err := c.doRequest(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Results []confluenceContent `json:"results"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("解析 Confluence 搜索结果失败: %w", err)
	}
	out := make([]components.WikiPageSummary, 0, len(resp.Results))
	for _, r := range resp.Results {
		out = append(out, components.WikiPageSummary{
			PageID:    strings.TrimSpace(r.ID),
			SpaceKey:  strings.TrimSpace(r.Space.Key),
			SpaceName: strings.TrimSpace(r.Space.Name),
			Title:     strings.TrimSpace(r.Title),
			Excerpt:   strings.TrimSpace(stripTagsFallback(r.Excerpt)),
			Version:   r.Version.Number,
			UpdatedAt: strings.TrimSpace(r.Version.When),
			WebURL:    c.resolveWebURL(r.Links.WebUI),
		})
	}
	return out, nil
}

func (c *Client) ListSpacePages(ctx context.Context, spaceKey, rootPageID string, limit int) ([]components.WikiPage, error) {
	sk := strings.TrimSpace(spaceKey)
	rootID := strings.TrimSpace(rootPageID)
	if sk == "" && rootID == "" {
		return nil, errors.New("同步 Confluence 至少需要指定 space_key 或 root_page_id")
	}
	if limit <= 0 || limit > 2000 {
		limit = 500
	}

	if rootID != "" {
		return c.listSubtreePages(ctx, rootID, limit)
	}

	out := make([]components.WikiPage, 0, 64)
	start := 0
	pageSize := 50
	for len(out) < limit {
		if rem := limit - len(out); rem < pageSize {
			pageSize = rem
		}
		endpoint := fmt.Sprintf("/rest/api/content?type=page&spaceKey=%s&status=current&limit=%d&start=%d&expand=body.storage,version,space,ancestors",
			url.QueryEscape(sk), pageSize, start)
		data, _, err := c.doRequest(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Results []confluenceContent `json:"results"`
			Size    int                 `json:"size"`
			Links   struct {
				Next string `json:"next"`
			} `json:"_links"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, fmt.Errorf("解析 Confluence 页面列表失败: %w", err)
		}
		for _, item := range resp.Results {
			out = append(out, c.toWikiPage(item))
		}
		if resp.Size == 0 || len(resp.Results) == 0 || strings.TrimSpace(resp.Links.Next) == "" {
			break
		}
		start += len(resp.Results)
	}
	return out, nil
}

func (c *Client) listSubtreePages(ctx context.Context, rootPageID string, limit int) ([]components.WikiPage, error) {
	rootPage, err := c.GetPage(ctx, rootPageID)
	if err != nil {
		return nil, err
	}
	out := []components.WikiPage{rootPage}
	seen := map[string]bool{rootPage.PageID: true}
	queue := []string{rootPage.PageID}

	for len(queue) > 0 && len(out) < limit {
		parentID := queue[0]
		queue = queue[1:]
		start := 0
		for len(out) < limit {
			pageSize := 50
			if rem := limit - len(out); rem < pageSize {
				pageSize = rem
			}
			endpoint := fmt.Sprintf("/rest/api/content/%s/child/page?limit=%d&start=%d&expand=body.storage,version,space,ancestors",
				url.PathEscape(parentID), pageSize, start)
			data, _, err := c.doRequest(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				return nil, err
			}
			var resp struct {
				Results []confluenceContent `json:"results"`
				Size    int                 `json:"size"`
				Links   struct {
					Next string `json:"next"`
				} `json:"_links"`
			}
			if err := json.Unmarshal(data, &resp); err != nil {
				return nil, fmt.Errorf("解析 Confluence 子页面列表失败: %w", err)
			}
			for _, item := range resp.Results {
				wp := c.toWikiPage(item)
				if seen[wp.PageID] {
					continue
				}
				seen[wp.PageID] = true
				out = append(out, wp)
				queue = append(queue, wp.PageID)
			}
			if resp.Size == 0 || len(resp.Results) == 0 || strings.TrimSpace(resp.Links.Next) == "" {
				break
			}
			start += len(resp.Results)
		}
	}
	return out, nil
}

var (
	reNumericID    = regexp.MustCompile(`^\d+$`)
	reSpacesPageID = regexp.MustCompile(`/spaces/[^/]+/pages/(\d+)`)
	reDisplayURL   = regexp.MustCompile(`/display/([^/]+)/(.+)$`)
)

func (c *Client) resolvePageID(ctx context.Context, pageIDOrURL string) (string, error) {
	raw := strings.TrimSpace(pageIDOrURL)
	if raw == "" {
		return "", errors.New("page_id 或页面 URL 不能为空")
	}
	if reNumericID.MatchString(raw) {
		return raw, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("无法解析 Confluence 页面标识 %q: %w", raw, err)
	}
	if pid := strings.TrimSpace(parsed.Query().Get("pageId")); reNumericID.MatchString(pid) {
		return pid, nil
	}
	if m := reSpacesPageID.FindStringSubmatch(parsed.Path); len(m) == 2 {
		return m[1], nil
	}
	if m := reDisplayURL.FindStringSubmatch(parsed.Path); len(m) == 3 {
		spaceKey := m[1]
		rawTitle := strings.ReplaceAll(m[2], "+", " ")
		if unesc, uerr := url.PathUnescape(rawTitle); uerr == nil {
			rawTitle = unesc
		}
		endpoint := fmt.Sprintf("/rest/api/content?type=page&spaceKey=%s&title=%s&limit=1",
			url.QueryEscape(spaceKey), url.QueryEscape(rawTitle))
		data, _, rerr := c.doRequest(ctx, http.MethodGet, endpoint, nil)
		if rerr != nil {
			return "", rerr
		}
		var resp struct {
			Results []struct {
				ID string `json:"id"`
			} `json:"results"`
		}
		if jerr := json.Unmarshal(data, &resp); jerr != nil {
			return "", jerr
		}
		if len(resp.Results) == 0 || strings.TrimSpace(resp.Results[0].ID) == "" {
			return "", fmt.Errorf("未在空间 %s 找到标题为 %q 的页面", spaceKey, rawTitle)
		}
		return strings.TrimSpace(resp.Results[0].ID), nil
	}
	return "", fmt.Errorf("无法从 %q 提取 Confluence pageId（支持数字 ID、pageId= 参数、/spaces/.../pages/<id> 或 /display/<SPACE>/<Title>）", raw)
}

func (c *Client) GetPage(ctx context.Context, pageIDOrURL string) (components.WikiPage, error) {
	pageID, err := c.resolvePageID(ctx, pageIDOrURL)
	if err != nil {
		return components.WikiPage{}, err
	}
	endpoint := fmt.Sprintf("/rest/api/content/%s?expand=body.storage,version,space,ancestors", url.PathEscape(pageID))
	data, _, err := c.doRequest(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return components.WikiPage{}, err
	}
	var item confluenceContent
	if err := json.Unmarshal(data, &item); err != nil {
		return components.WikiPage{}, fmt.Errorf("解析 Confluence 页面内容失败: %w", err)
	}
	return c.toWikiPage(item), nil
}

func (c *Client) CreatePage(ctx context.Context, in components.WikiCreatePageInput) (components.WikiPage, error) {
	spaceKey := strings.TrimSpace(in.SpaceKey)
	title := strings.TrimSpace(in.Title)
	if spaceKey == "" || title == "" {
		return components.WikiPage{}, errors.New("创建 Confluence 页面需填写 space_key 和 title")
	}
	format := strings.ToLower(strings.TrimSpace(in.ContentFormat))
	if format == "" {
		format = "markdown"
	}
	var storageValue string
	switch format {
	case "markdown":
		storageValue = MarkdownToStorage(in.Content)
	case "storage":
		storageValue = in.Content
	default:
		return components.WikiPage{}, fmt.Errorf("不支持的 content_format %q（支持 markdown 或 storage）", in.ContentFormat)
	}

	payload := map[string]any{
		"type":  "page",
		"title": title,
		"space": map[string]string{"key": spaceKey},
		"body": map[string]any{
			"storage": map[string]string{
				"value":          storageValue,
				"representation": "storage",
			},
		},
	}
	if pid := strings.TrimSpace(in.ParentPageID); pid != "" {
		payload["ancestors"] = []map[string]string{{"id": pid}}
	}

	data, _, err := c.doRequest(ctx, http.MethodPost, "/rest/api/content?expand=body.storage,version,space,ancestors", payload)
	if err != nil {
		return components.WikiPage{}, err
	}
	var created confluenceContent
	if err := json.Unmarshal(data, &created); err != nil {
		return components.WikiPage{}, fmt.Errorf("解析新建 Confluence 页面结果失败: %w", err)
	}
	return c.toWikiPage(created), nil
}

func (c *Client) UpdatePage(ctx context.Context, in components.WikiUpdatePageInput) (components.WikiPage, error) {
	if strings.TrimSpace(in.PageID) == "" {
		return components.WikiPage{}, errors.New("更新 Confluence 页面需提供 page_id")
	}
	if in.ExpectedVersion <= 0 {
		return components.WikiPage{}, errors.New("更新 Confluence 页面必须提供当前版本号 expected_version（乐观锁防并发覆盖）")
	}
	format := strings.ToLower(strings.TrimSpace(in.ContentFormat))
	if format == "" {
		format = "markdown"
	}
	if format != "markdown" && format != "storage" {
		return components.WikiPage{}, fmt.Errorf("不支持的 content_format %q（支持 markdown 或 storage）", in.ContentFormat)
	}

	current, err := c.GetPage(ctx, in.PageID)
	if err != nil {
		return components.WikiPage{}, err
	}
	if current.Version != in.ExpectedVersion {
		return components.WikiPage{}, fmt.Errorf("版本冲突：Confluence 当前版本为 v%d，与传入 expected_version=v%d 不一致；请先重新读取最新页面后再更新", current.Version, in.ExpectedVersion)
	}
	if format == "markdown" && current.HasComplexMacros && !in.ForceOverwriteMacros {
		return components.WikiPage{}, fmt.Errorf("写入拦截：目标页面包含复杂 Confluence 宏/布局（%s），直接用 Markdown 整页覆写会破坏原排版；请先读取 raw_storage 并使用 content_format=\"storage\" 精确回写（如确认覆盖可显式设置 force_overwrite_macros=true）", strings.Join(current.ComplexMacros, ", "))
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = current.Title
	}
	storageValue := in.Content
	if format == "markdown" {
		storageValue = MarkdownToStorage(in.Content)
	}

	versionObj := map[string]any{
		"number": current.Version + 1,
	}
	if msg := strings.TrimSpace(in.VersionMessage); msg != "" {
		versionObj["message"] = msg
	}
	payload := map[string]any{
		"id":      current.PageID,
		"type":    "page",
		"title":   title,
		"space":   map[string]string{"key": current.SpaceKey},
		"version": versionObj,
		"body": map[string]any{
			"storage": map[string]string{
				"value":          storageValue,
				"representation": "storage",
			},
		},
	}
	if current.ParentID != "" {
		payload["ancestors"] = []map[string]string{{"id": current.ParentID}}
	}

	endpoint := fmt.Sprintf("/rest/api/content/%s?expand=body.storage,version,space,ancestors", url.PathEscape(current.PageID))
	data, _, err := c.doRequest(ctx, http.MethodPut, endpoint, payload)
	if err != nil {
		return components.WikiPage{}, err
	}
	var updated confluenceContent
	if err := json.Unmarshal(data, &updated); err != nil {
		return components.WikiPage{}, fmt.Errorf("解析更新 Confluence 页面结果失败: %w", err)
	}
	return c.toWikiPage(updated), nil
}

type confluenceContent struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Title   string `json:"title"`
	Excerpt string `json:"excerpt"`
	Space   struct {
		Key  string `json:"key"`
		Name string `json:"name"`
	} `json:"space"`
	Version struct {
		Number int    `json:"number"`
		When   string `json:"when"`
		By     struct {
			Username    string `json:"username"`
			DisplayName string `json:"displayName"`
		} `json:"by"`
	} `json:"version"`
	Ancestors []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"ancestors"`
	Body struct {
		Storage struct {
			Value string `json:"value"`
		} `json:"storage"`
	} `json:"body"`
	Links struct {
		WebUI string `json:"webui"`
	} `json:"_links"`
}

func (c *Client) toWikiPage(item confluenceContent) components.WikiPage {
	rawStorage := item.Body.Storage.Value
	md, hasComplex, macros := StorageToMarkdown(rawStorage)
	var parentID string
	var ancTitles []string
	for _, a := range item.Ancestors {
		if t := strings.TrimSpace(a.Title); t != "" {
			ancTitles = append(ancTitles, t)
		}
		if id := strings.TrimSpace(a.ID); id != "" {
			parentID = id
		}
	}
	updatedBy := strings.TrimSpace(item.Version.By.DisplayName)
	if updatedBy == "" {
		updatedBy = strings.TrimSpace(item.Version.By.Username)
	}
	return components.WikiPage{
		PageID:           strings.TrimSpace(item.ID),
		SpaceKey:         strings.TrimSpace(item.Space.Key),
		SpaceName:        strings.TrimSpace(item.Space.Name),
		ParentID:         parentID,
		AncestorTitles:   ancTitles,
		Title:            strings.TrimSpace(item.Title),
		Version:          item.Version.Number,
		UpdatedAt:        strings.TrimSpace(item.Version.When),
		UpdatedBy:        updatedBy,
		WebURL:           c.resolveWebURL(item.Links.WebUI),
		Markdown:         md,
		RawStorage:       rawStorage,
		HasComplexMacros: hasComplex,
		ComplexMacros:    macros,
	}
}

func (c *Client) resolveWebURL(webui string) string {
	w := strings.TrimSpace(webui)
	if w == "" {
		return ""
	}
	if strings.HasPrefix(w, "http://") || strings.HasPrefix(w, "https://") {
		return w
	}
	if !strings.HasPrefix(w, "/") {
		w = "/" + w
	}
	return c.cfg.BaseURL + w
}
