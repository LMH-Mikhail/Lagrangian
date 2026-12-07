// Package jira implements the components.IssueTracker adapter for Jira
// Data Center / Server (REST API v2) and Jira Cloud without hardcoding any
// organization domain, project key, or localized status names.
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

// TestConnection verifies credentials against GET /rest/api/2/myself.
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

// ListStatuses queries GET /rest/api/2/status to discover the actual localized
// status names configured on the target Jira instance.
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

// SearchIssues builds a safe JQL query from configurable project, status whitelist,
// assignee ("currentUser()" supported), and keyword / exact key.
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

// GetIssueDetail fetches full description, recent comments, and attachment
// metadata for a single Jira issue via GET /rest/api/2/issue/{key}.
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

// DownloadAttachment downloads a Jira attachment using the connection's auth
// credentials, restricting requests to the configured Jira host to prevent SSRF.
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

// BuildJQL constructs a deterministic JQL expression from structured query filters.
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
