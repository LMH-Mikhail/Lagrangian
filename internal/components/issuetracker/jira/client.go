// Package jira 实现面向 Jira Data Center / Server（REST API v2）及 Jira Cloud 的
// L2 components.IssueTracker 适配器。
//
// 架构与安全约定：
//   - 严格保持组织/语言中性：不在代码中硬编码任何域名、项目前缀或具体语言状态名，
//     而是通过 ListStatuses 动态探测实例状态，并通过 statusCategory 映射中性状态分类（todo/in_progress/done）；
//   - 认证支持 Personal Access Token（Bearer）与 Basic Auth（Base64 username:secret），凭据仅存于内存；
//   - BuildJQL 统一执行 JQL 字符串转义与精确工单号识别（避免注入风险）；
//   - DownloadAttachment 强制校验目标 URL Host 与已配置 BaseURL 一致，并限制最大下载字节数，防范 SSRF 与凭据泄露。
package jira

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
)

var issueKeyPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*-[0-9]+$`)

type Config struct {
	ID       string
	Name     string
	BaseURL  string
	AuthType string // "pat" | "basic"
	Username string
	Secret   string
}

type Client struct {
	cfg  Config
	http *http.Client
}

var _ components.IssueTracker = (*Client)(nil)

func init() {
	components.RegisterIssueTrackerDriver(components.IssueTrackerDriverSpec{
		Driver:             "jira",
		SupportedAuthTypes: []string{"pat", "basic"},
		DefaultAuthType:    "pat",
		NewClient: func(cfg components.DriverConfig) components.IssueTracker {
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

func New(cfg Config) *Client {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	return &Client{
		cfg:  cfg,
		http: &http.Client{Timeout: 20 * time.Second},
	}
}

func (c *Client) ID() string            { return c.cfg.ID }
func (c *Client) Kind() components.Kind { return components.KindIssueTracker }
func (c *Client) Driver() string        { return "jira" }
func (c *Client) Name() string          { return c.cfg.Name }

func (c *Client) Health(ctx context.Context) components.Status {
	who, err := c.TestConnection(ctx)
	now := time.Now().UTC()
	if err != nil {
		return components.Status{
			ID:        c.cfg.ID,
			Kind:      components.KindIssueTracker,
			Driver:    "jira",
			Name:      c.cfg.Name,
			Enabled:   true,
			State:     components.HealthDegraded,
			Detail:    err.Error(),
			CheckedAt: now,
		}
	}
	return components.Status{
		ID:        c.cfg.ID,
		Kind:      components.KindIssueTracker,
		Driver:    "jira",
		Name:      c.cfg.Name,
		Enabled:   true,
		State:     components.HealthReady,
		Detail:    fmt.Sprintf("已连接 Jira (%s)", who),
		CheckedAt: now,
	}
}

// TestConnection 调用 GET /rest/api/2/myself 验证凭据有效性并返回当前用户标识。
func (c *Client) TestConnection(ctx context.Context) (string, error) {
	var me struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
		Email       string `json:"emailAddress"`
	}
	if err := c.getJSON(ctx, "/rest/api/2/myself", nil, &me); err != nil {
		return "", err
	}
	switch {
	case me.DisplayName != "":
		return me.DisplayName, nil
	case me.Name != "":
		return me.Name, nil
	case me.Email != "":
		return me.Email, nil
	default:
		return "authenticated", nil
	}
}

// ListStatuses 调用 GET /rest/api/2/status 动态拉取目标 Jira 实例真实配置的状态名列表，
// 供 L3 配置页筛选使用，避免在代码中硬编码特定语言的状态文案。
func (c *Client) ListStatuses(ctx context.Context) ([]string, error) {
	var raw []struct {
		Name string `json:"name"`
	}
	if err := c.getJSON(ctx, "/rest/api/2/status", nil, &raw); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		name := strings.TrimSpace(item.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

// SearchIssues 将结构化 IssueQuery 编译为安全 JQL 并调用 GET /rest/api/2/search，
// 返回包含归一化 StatusCategory（todo/in_progress/done）的工单摘要列表。
func (c *Client) SearchIssues(ctx context.Context, query components.IssueQuery) ([]components.IssueItem, error) {
	jql := BuildJQL(query)
	q := url.Values{}
	q.Set("jql", jql)
	q.Set("maxResults", "50")
	q.Set("fields", "summary,status,assignee,updated")

	var resp struct {
		Issues []struct {
			Key    string `json:"key"`
			Fields struct {
				Summary string `json:"summary"`
				Status  struct {
					Name           string `json:"name"`
					StatusCategory *struct {
						Key  string `json:"key"`
						Name string `json:"name"`
					} `json:"statusCategory"`
				} `json:"status"`
				Assignee *struct {
					DisplayName string `json:"displayName"`
					Name        string `json:"name"`
				} `json:"assignee"`
			} `json:"fields"`
		} `json:"issues"`
	}
	if err := c.getJSON(ctx, "/rest/api/2/search", q, &resp); err != nil {
		return nil, err
	}

	items := make([]components.IssueItem, 0, len(resp.Issues))
	for _, it := range resp.Issues {
		assignee := ""
		if it.Fields.Assignee != nil {
			assignee = it.Fields.Assignee.DisplayName
			if assignee == "" {
				assignee = it.Fields.Assignee.Name
			}
		}
		cat := ""
		if it.Fields.Status.StatusCategory != nil {
			cat = normalizeJiraStatusCategory(it.Fields.Status.StatusCategory.Key, it.Fields.Status.StatusCategory.Name)
		}
		items = append(items, components.IssueItem{
			Key:            it.Key,
			Title:          it.Fields.Summary,
			Status:         it.Fields.Status.Name,
			StatusCategory: cat,
			Assignee:       assignee,
			WebURL:         c.cfg.BaseURL + "/browse/" + it.Key,
		})
	}
	return items, nil
}

// GetIssueDetail 调用 GET /rest/api/2/issue/{key} 获取单个工单的正文描述、
// 最近 15 条评论以及附件元数据（不直接下载附件二进制内容）。
func (c *Client) GetIssueDetail(ctx context.Context, key string) (components.IssueDetail, error) {
	cleanKey := strings.ToUpper(strings.TrimSpace(key))
	if cleanKey == "" {
		return components.IssueDetail{}, fmt.Errorf("工单号不能为空")
	}
	q := url.Values{}
	q.Set("fields", "summary,description,status,priority,assignee,reporter,comment,attachment")

	var resp struct {
		Key    string `json:"key"`
		Fields struct {
			Summary     string `json:"summary"`
			Description string `json:"description"`
			Status      struct {
				Name           string `json:"name"`
				StatusCategory *struct {
					Key  string `json:"key"`
					Name string `json:"name"`
				} `json:"statusCategory"`
			} `json:"status"`
			Priority *struct {
				Name string `json:"name"`
			} `json:"priority"`
			Assignee *struct {
				DisplayName string `json:"displayName"`
				Name        string `json:"name"`
			} `json:"assignee"`
			Reporter *struct {
				DisplayName string `json:"displayName"`
				Name        string `json:"name"`
			} `json:"reporter"`
			Comment *struct {
				Comments []struct {
					Author *struct {
						DisplayName string `json:"displayName"`
						Name        string `json:"name"`
					} `json:"author"`
					Body    string `json:"body"`
					Created string `json:"created"`
				} `json:"comments"`
			} `json:"comment"`
			Attachment []struct {
				ID       string `json:"id"`
				Filename string `json:"filename"`
				MimeType string `json:"mimeType"`
				Size     int64  `json:"size"`
				Content  string `json:"content"`
			} `json:"attachment"`
		} `json:"fields"`
	}

	if err := c.getJSON(ctx, "/rest/api/2/issue/"+url.PathEscape(cleanKey), q, &resp); err != nil {
		return components.IssueDetail{}, err
	}

	pickUser := func(u *struct {
		DisplayName string `json:"displayName"`
		Name        string `json:"name"`
	}) string {
		if u == nil {
			return ""
		}
		if strings.TrimSpace(u.DisplayName) != "" {
			return strings.TrimSpace(u.DisplayName)
		}
		return strings.TrimSpace(u.Name)
	}

	detCat := ""
	if resp.Fields.Status.StatusCategory != nil {
		detCat = normalizeJiraStatusCategory(resp.Fields.Status.StatusCategory.Key, resp.Fields.Status.StatusCategory.Name)
	}
	det := components.IssueDetail{
		IssueItem: components.IssueItem{
			Key:            resp.Key,
			Title:          resp.Fields.Summary,
			Status:         resp.Fields.Status.Name,
			StatusCategory: detCat,
			Assignee:       pickUser(resp.Fields.Assignee),
			WebURL:         c.cfg.BaseURL + "/browse/" + resp.Key,
		},
		ConnectionID: c.cfg.ID,
		Reporter:     pickUser(resp.Fields.Reporter),
		Description:  strings.TrimSpace(resp.Fields.Description),
	}
	if resp.Fields.Priority != nil {
		det.Priority = strings.TrimSpace(resp.Fields.Priority.Name)
	}
	if resp.Fields.Comment != nil && len(resp.Fields.Comment.Comments) > 0 {
		all := resp.Fields.Comment.Comments
		if len(all) > 15 {
			all = all[len(all)-15:]
		}
		for _, cm := range all {
			det.Comments = append(det.Comments, components.IssueComment{
				Author:    pickUser(cm.Author),
				Body:      strings.TrimSpace(cm.Body),
				CreatedAt: strings.TrimSpace(cm.Created),
			})
		}
	}
	for _, att := range resp.Fields.Attachment {
		det.Attachments = append(det.Attachments, components.IssueAttachment{
			ID:         att.ID,
			Filename:   att.Filename,
			MimeType:   att.MimeType,
			SizeBytes:  att.Size,
			ContentURL: att.Content,
		})
	}
	return det, nil
}

// DownloadAttachment 使用当前连接的认证凭据下载 Jira 附件。
// 安全边界：强制校验目标 Host 必须与已配置 BaseURL 的 Host 一致（防止 SSRF 导致 Authorization 头泄露到第三方主机），
// 并使用 maxBytes+1 限流读取，超出上限立即中止并返回明确错误。
func (c *Client) DownloadAttachment(ctx context.Context, contentURL string, maxBytes int64) ([]byte, string, error) {
	if c.cfg.BaseURL == "" {
		return nil, "", fmt.Errorf("Jira base_url 未配置")
	}
	target := strings.TrimSpace(contentURL)
	if target == "" {
		return nil, "", fmt.Errorf("附件地址为空")
	}
	if strings.HasPrefix(target, "/") {
		target = c.cfg.BaseURL + target
	}
	baseParsed, err := url.Parse(c.cfg.BaseURL)
	if err != nil {
		return nil, "", err
	}
	targetParsed, err := url.Parse(target)
	if err != nil {
		return nil, "", err
	}
	if !strings.EqualFold(baseParsed.Host, targetParsed.Host) {
		return nil, "", fmt.Errorf("安全拦截：附件域名 %q 与已配置工单服务域名不匹配", targetParsed.Host)
	}
	if maxBytes <= 0 {
		maxBytes = 10 << 20
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, "", err
	}
	if c.cfg.Secret != "" {
		if strings.EqualFold(c.cfg.AuthType, "basic") {
			cred := base64.StdEncoding.EncodeToString([]byte(c.cfg.Username + ":" + c.cfg.Secret))
			req.Header.Set("Authorization", "Basic "+cred)
		} else {
			req.Header.Set("Authorization", "Bearer "+c.cfg.Secret)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("下载工单附件失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("下载工单附件失败 (HTTP %d)", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxBytes {
		return nil, "", fmt.Errorf("附件体积超出上限 (%d 字节)", maxBytes)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

// BuildJQL 将结构化筛选条件编译为确定性 JQL：
//   - 当未显式指定 Statuses 且 ExcludeDone=true 时，自动注入语言无关的 statusCategory != Done；
//   - Assignee 为 "currentUser()" 或 "me" 时映射为 JQL 函数 currentUser()；
//   - Keyword 符合标准工单号格式（如 PROJ-123）时走精确 key =，否则走 summary ~ 模糊匹配；
//   - 所有字面量均经 quoteJQL 转义，防止 JQL 语法破坏。
func BuildJQL(query components.IssueQuery) string {
	var clauses []string
	if proj := strings.TrimSpace(query.ProjectKey); proj != "" {
		clauses = append(clauses, fmt.Sprintf("project = %s", quoteJQL(proj)))
	}
	if len(query.Statuses) > 0 {
		quoted := make([]string, 0, len(query.Statuses))
		for _, st := range query.Statuses {
			if t := strings.TrimSpace(st); t != "" {
				quoted = append(quoted, quoteJQL(t))
			}
		}
		if len(quoted) > 0 {
			clauses = append(clauses, "status in ("+strings.Join(quoted, ", ")+")")
		}
	} else if query.ExcludeDone {
		clauses = append(clauses, "statusCategory != Done")
	}
	if assignee := strings.TrimSpace(query.Assignee); assignee != "" {
		if strings.EqualFold(assignee, "currentUser()") || strings.EqualFold(assignee, "me") {
			clauses = append(clauses, "assignee = currentUser()")
		} else {
			clauses = append(clauses, fmt.Sprintf("assignee = %s", quoteJQL(assignee)))
		}
	}
	if kw := strings.TrimSpace(query.Keyword); kw != "" {
		if issueKeyPattern.MatchString(kw) {
			clauses = append(clauses, fmt.Sprintf("key = %s", quoteJQL(strings.ToUpper(kw))))
		} else {
			clauses = append(clauses, fmt.Sprintf("summary ~ %s", quoteJQL(kw)))
		}
	}
	if len(clauses) == 0 {
		return "ORDER BY updated DESC"
	}
	return strings.Join(clauses, " AND ") + " ORDER BY updated DESC"
}

// normalizeJiraStatusCategory 将 Jira statusCategory 的 key（new/indeterminate/done）或标准英文名
// 映射为平台统一的中性三态（todo / in_progress / done）。
func normalizeJiraStatusCategory(key, name string) string {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "new":
		return "todo"
	case "indeterminate":
		return "in_progress"
	case "done":
		return "done"
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "to do":
		return "todo"
	case "in progress":
		return "in_progress"
	case "done":
		return "done"
	}
	return ""
}

func quoteJQL(v string) string {
	escaped := strings.ReplaceAll(v, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

func (c *Client) getJSON(ctx context.Context, apiPath string, query url.Values, dst any) error {
	if c.cfg.BaseURL == "" {
		return fmt.Errorf("Jira base_url 未配置")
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
		if strings.EqualFold(c.cfg.AuthType, "basic") {
			cred := base64.StdEncoding.EncodeToString([]byte(c.cfg.Username + ":" + c.cfg.Secret))
			req.Header.Set("Authorization", "Basic "+cred)
		} else {
			req.Header.Set("Authorization", "Bearer "+c.cfg.Secret)
		}
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("Jira 网络请求失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("Jira 认证失败 (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("Jira 返回错误 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("解析 Jira 响应失败: %w", err)
	}
	return nil
}
