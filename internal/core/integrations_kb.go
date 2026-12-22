// 本文件实现外部集成连接（CodeHost / IssueTracker / AgentOrchestrator / WikiProvider）
// 与通用知识库（local_dir / remote_git / wiki）的全生命周期管理、凭据加密存储与任务远端链接同步。
// 关键不变量：新建连接或变更鉴权字段前强制执行远端连通性校验；落库失败时回滚清理凭据；
// 知识库写入与删除严格执行 ReadOnly 与 Wiki 防误删安全边界。
package core

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/knowledge"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// --- External Integration Connections (CodeHost / IssueTracker via L2 Registry) ---

// CreateConnectionInput 定义创建或草稿测试外部集成连接的入参；编辑态测试时可传 ConnectionID 复用已存凭据。
type CreateConnectionInput struct {
	ConnectionID string            `json:"connection_id,omitempty"` // 可选：编辑已有连接测试草稿且未重填 Secret 时用于复用库中凭据
	Kind         string            `json:"kind"`                    // "code_host" | "issue_tracker" | "agent_orchestrator" | "wiki_provider"
	Driver       string            `json:"driver"`                  // 各组件族已注册驱动名（如 gitlab/github/jira/multica/confluence）
	Name         string            `json:"name"`
	BaseURL      string            `json:"base_url"`
	AuthType     string            `json:"auth_type"` // "pat" | "basic" | "oauth_password"
	Username     string            `json:"username"`
	Secret       string            `json:"secret"`
	Options      map[string]string `json:"options"`
	Enabled      *bool             `json:"enabled"`
}

// UpdateConnectionInput 定义外部集成连接的局部更新字段；nil 字段保持原值。
type UpdateConnectionInput struct {
	Name     *string            `json:"name"`
	BaseURL  *string            `json:"base_url"`
	AuthType *string            `json:"auth_type"`
	Username *string            `json:"username"`
	Secret   *string            `json:"secret"`
	Options  *map[string]string `json:"options"`
	Enabled  *bool              `json:"enabled"`
}

// ListConnections 按连接类型（传空返回全部）查询已保存的外部集成连接列表。
func (s *Service) ListConnections(ctx context.Context, kind string) ([]domain.IntegrationConnection, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListConnections(ctx, strings.TrimSpace(kind))
}

func inferDriverKind(kind, driver string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	d := strings.ToLower(strings.TrimSpace(driver))
	if k == "" {
		if _, ok := components.GetCodeHostDriver(d); ok {
			k = "code_host"
		} else if _, ok := components.GetIssueTrackerDriver(d); ok {
			k = "issue_tracker"
		} else if _, ok := components.GetOrchestratorDriver(d); ok {
			k = "agent_orchestrator"
		} else if _, ok := components.GetWikiDriver(d); ok {
			k = "wiki_provider"
		}
	}
	switch k {
	case "code_host":
		if _, ok := components.GetCodeHostDriver(d); ok {
			return k, nil
		}
	case "issue_tracker":
		if _, ok := components.GetIssueTrackerDriver(d); ok {
			return k, nil
		}
	case "agent_orchestrator":
		if _, ok := components.GetOrchestratorDriver(d); ok {
			return k, nil
		}
	case "wiki_provider":
		if _, ok := components.GetWikiDriver(d); ok {
			return k, nil
		}
	}
	return "", fmt.Errorf("%w: 当前支持 code_host(%s)、issue_tracker(%s)、agent_orchestrator(%s) 与 wiki_provider(%s)",
		ErrValidation,
		strings.Join(components.SupportedCodeHostDrivers(), "/"),
		strings.Join(components.SupportedIssueTrackerDrivers(), "/"),
		strings.Join(components.SupportedOrchestratorDrivers(), "/"),
		strings.Join(components.SupportedWikiDrivers(), "/"))
}

func normalizeDriverBaseURL(kind, driver, raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "code_host":
		if spec, ok := components.GetCodeHostDriver(driver); ok && spec.NormalizeBaseURL != nil {
			return spec.NormalizeBaseURL(u)
		}
	case "issue_tracker":
		if spec, ok := components.GetIssueTrackerDriver(driver); ok && spec.NormalizeBaseURL != nil {
			return spec.NormalizeBaseURL(u)
		}
	case "agent_orchestrator":
		if spec, ok := components.GetOrchestratorDriver(driver); ok && spec.NormalizeBaseURL != nil {
			return spec.NormalizeBaseURL(u)
		}
	case "wiki_provider":
		if spec, ok := components.GetWikiDriver(driver); ok && spec.NormalizeBaseURL != nil {
			return spec.NormalizeBaseURL(u)
		}
	}
	return u
}

func (s *Service) verifyConnectionDraft(
	ctx context.Context,
	kind, driver, baseURL, authType, username, rawSecret string,
	existingConn *domain.IntegrationConnection,
	includeStatuses bool,
) (identity string, secretToStore string, statuses []string, err error) {
	switch kind {
	case "code_host":
		spec, ok := components.GetCodeHostDriver(driver)
		if !ok {
			return "", "", nil, fmt.Errorf("不支持的代码托管驱动 %q", driver)
		}
		if authType == "oauth_password" {
			if spec.ExchangePasswordToken == nil {
				return "", "", nil, fmt.Errorf("驱动 %s 不支持 oauth_password 认证", driver)
			}
			if rawSecret == "" && existingConn != nil && existingConn.AuthType == "oauth_password" {
				testConn := *existingConn
				testConn.BaseURL = baseURL
				testConn.Username = username
				client, berr := s.openCodeHost(ctx, testConn)
				if berr != nil {
					return "", "", nil, berr
				}
				ident, terr := client.TestConnection(ctx)
				return ident, "", nil, terr
			}
			if username == "" || rawSecret == "" {
				return "", "", nil, fmt.Errorf("%s OAuth2 密码登录需填写用户名和密码", driver)
			}
			sess, xerr := spec.ExchangePasswordToken(ctx, baseURL, username, rawSecret)
			if xerr != nil {
				return "", "", nil, xerr
			}
			client := spec.NewClient(components.DriverConfig{
				BaseURL:  baseURL,
				AuthType: authType,
				Username: username,
				Secret:   sess.AccessToken,
			})
			ident, terr := client.TestConnection(ctx)
			if terr != nil {
				return "", "", nil, terr
			}
			enc, merr := sess.MarshalString()
			if merr != nil {
				return "", "", nil, merr
			}
			return ident, enc, nil, nil
		}
		effectiveSec := rawSecret
		if effectiveSec == "" && existingConn != nil {
			effectiveSec, _ = s.resolveSecret(existingConn.SecretRef)
		}
		if effectiveSec == "" {
			return "", "", nil, fmt.Errorf("请填写 %s Personal Access Token", driver)
		}
		client := spec.NewClient(components.DriverConfig{
			BaseURL:  baseURL,
			AuthType: authType,
			Username: username,
			Secret:   effectiveSec,
		})
		ident, terr := client.TestConnection(ctx)
		if terr != nil {
			return "", "", nil, terr
		}
		return ident, rawSecret, nil, nil

	case "issue_tracker":
		spec, ok := components.GetIssueTrackerDriver(driver)
		if !ok {
			return "", "", nil, fmt.Errorf("不支持的外部工单驱动 %q", driver)
		}
		effectiveSec := rawSecret
		if effectiveSec == "" && existingConn != nil {
			effectiveSec, _ = s.resolveSecret(existingConn.SecretRef)
		}
		if authType == "basic" && (username == "" || effectiveSec == "") {
			return "", "", nil, fmt.Errorf("%s Basic 认证需填写用户名和密码/Token", driver)
		}
		if authType == "pat" && effectiveSec == "" {
			return "", "", nil, fmt.Errorf("请填写 %s PAT", driver)
		}
		tracker := spec.NewClient(components.DriverConfig{
			BaseURL:  baseURL,
			AuthType: authType,
			Username: username,
			Secret:   effectiveSec,
		})
		ident, terr := tracker.TestConnection(ctx)
		if terr != nil {
			return "", "", nil, terr
		}
		if includeStatuses {
			statuses, _ = tracker.ListStatuses(ctx)
		}
		return ident, rawSecret, statuses, nil

	case "agent_orchestrator":
		spec, ok := components.GetOrchestratorDriver(driver)
		if !ok {
			return "", "", nil, fmt.Errorf("不支持的外部编排平台驱动 %q", driver)
		}
		effectiveSec := rawSecret
		if effectiveSec == "" && existingConn != nil {
			effectiveSec, _ = s.resolveSecret(existingConn.SecretRef)
		}
		if effectiveSec == "" {
			return "", "", nil, fmt.Errorf("请填写 %s Personal Access Token", driver)
		}
		orch := spec.NewClient(components.DriverConfig{
			BaseURL:  baseURL,
			AuthType: authType,
			Username: username,
			Secret:   effectiveSec,
		})
		ident, terr := orch.TestConnection(ctx)
		if terr != nil {
			return "", "", nil, terr
		}
		return ident, rawSecret, nil, nil

	case "wiki_provider":
		spec, ok := components.GetWikiDriver(driver)
		if !ok {
			return "", "", nil, fmt.Errorf("不支持的 Wiki 驱动 %q", driver)
		}
		effectiveSec := rawSecret
		if effectiveSec == "" && existingConn != nil {
			effectiveSec, _ = s.resolveSecret(existingConn.SecretRef)
		}
		if authType == "basic" && (username == "" || effectiveSec == "") {
			return "", "", nil, fmt.Errorf("%s Basic 认证需填写账号和密码", driver)
		}
		if authType == "pat" && effectiveSec == "" {
			return "", "", nil, fmt.Errorf("请填写 %s Personal Access Token", driver)
		}
		wp := spec.NewClient(components.DriverConfig{
			BaseURL:  baseURL,
			AuthType: authType,
			Username: username,
			Secret:   effectiveSec,
		})
		ident, terr := wp.TestConnection(ctx)
		if terr != nil {
			return "", "", nil, terr
		}
		return ident, rawSecret, nil, nil
	default:
		return "", "", nil, fmt.Errorf("不支持的连接类型 %q", kind)
	}
}

// CreateConnection 校验参数与远端连通性后保存新集成连接：凭据加密写入 secretStore，
// 若数据库落盘失败则同步回滚删除已写入的凭据，避免孤立密钥残留。
func (s *Service) CreateConnection(ctx context.Context, in CreateConnectionInput) (domain.IntegrationConnection, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.IntegrationConnection{}, err
	}
	driver := strings.ToLower(strings.TrimSpace(in.Driver))
	kind, err := inferDriverKind(in.Kind, driver)
	if err != nil {
		return domain.IntegrationConnection{}, err
	}
	name := strings.TrimSpace(in.Name)
	baseURL := normalizeDriverBaseURL(kind, driver, in.BaseURL)
	if name == "" || baseURL == "" {
		return domain.IntegrationConnection{}, fmt.Errorf("%w: 连接名称与服务地址不能为空", ErrValidation)
	}
	authType := strings.ToLower(strings.TrimSpace(in.AuthType))
	if authType == "" {
		if kind == "wiki_provider" {
			authType = "basic"
		} else {
			authType = "pat"
		}
	}
	if err := validateConnectionAuthType(kind, driver, authType); err != nil {
		return domain.IntegrationConnection{}, err
	}
	username := strings.TrimSpace(in.Username)
	rawSecret := strings.TrimSpace(in.Secret)

	// 强制先验连通性再写凭据与数据库，确保库中不出现配置错误的无效连接。
	now := time.Now().UTC()
	_, secretToStore, _, verr := s.verifyConnectionDraft(ctx, kind, driver, baseURL, authType, username, rawSecret, nil, false)
	if verr != nil {
		return domain.IntegrationConnection{}, fmt.Errorf("%w: 连通性校验未通过，未保存连接：%v", ErrValidation, verr)
	}

	id := uuid.NewString()
	secretRef := ""
	if secretToStore != "" {
		if s.secretStore == nil {
			return domain.IntegrationConnection{}, errors.New("凭据存储不可用")
		}
		secretRef = "conn." + id + ".secret"
		if err := s.secretStore.Set(secretRef, secretToStore); err != nil {
			return domain.IntegrationConnection{}, fmt.Errorf("保存连接凭据失败: %w", err)
		}
	}

	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	conn := domain.IntegrationConnection{
		ID:            id,
		Kind:          kind,
		Driver:        driver,
		Name:          name,
		BaseURL:       baseURL,
		AuthType:      authType,
		Username:      username,
		SecretRef:     secretRef,
		HasSecret:     secretRef != "",
		Options:       in.Options,
		Enabled:       enabled,
		LastCheckedAt: now.Format(time.RFC3339),
		LastError:     "",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	created, err := store.CreateConnection(ctx, conn)
	if err != nil {
		// 回滚已写入的加密凭据，保证存储层与凭据库状态一致。
		if secretRef != "" && s.secretStore != nil {
			_ = s.secretStore.Delete(secretRef)
		}
		return domain.IntegrationConnection{}, err
	}
	return created, nil
}

// UpdateConnection 局部更新外部集成连接。只要地址、认证方式、用户名或凭据任一发生变更，
// 均会先执行远端连通性复核，校验通过后才更新凭据与数据库记录。
func (s *Service) UpdateConnection(ctx context.Context, id string, in UpdateConnectionInput) (domain.IntegrationConnection, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.IntegrationConnection{}, err
	}
	conn, err := store.GetConnection(ctx, id)
	if err != nil {
		return domain.IntegrationConnection{}, err
	}
	origBaseURL := conn.BaseURL
	origAuthType := conn.AuthType
	origUsername := conn.Username

	if in.Name != nil {
		if v := strings.TrimSpace(*in.Name); v != "" {
			conn.Name = v
		}
	}
	if in.BaseURL != nil {
		if v := normalizeDriverBaseURL(conn.Kind, conn.Driver, *in.BaseURL); v != "" {
			conn.BaseURL = v
		}
	}
	if in.AuthType != nil {
		v := strings.ToLower(strings.TrimSpace(*in.AuthType))
		if err := validateConnectionAuthType(conn.Kind, conn.Driver, v); err != nil {
			return domain.IntegrationConnection{}, err
		}
		conn.AuthType = v
	}
	if in.Username != nil {
		conn.Username = strings.TrimSpace(*in.Username)
	}
	if in.Options != nil {
		conn.Options = *in.Options
	}
	if in.Enabled != nil {
		conn.Enabled = *in.Enabled
	}

	newRawSecret := ""
	if in.Secret != nil {
		newRawSecret = strings.TrimSpace(*in.Secret)
	}
	credChanged := conn.BaseURL != origBaseURL || conn.AuthType != origAuthType || conn.Username != origUsername || newRawSecret != ""
	secretToStore := newRawSecret

	if credChanged {
		nowStr := time.Now().UTC().Format(time.RFC3339)
		existing := conn
		existing.AuthType = origAuthType
		_, preparedSecret, _, verr := s.verifyConnectionDraft(ctx, conn.Kind, conn.Driver, conn.BaseURL, conn.AuthType, conn.Username, newRawSecret, &existing, false)
		if verr != nil {
			return domain.IntegrationConnection{}, fmt.Errorf("%w: 连通性校验未通过，未保存修改：%v", ErrValidation, verr)
		}
		secretToStore = preparedSecret
		conn.LastCheckedAt = nowStr
		conn.LastError = ""
	}

	if secretToStore != "" {
		if s.secretStore == nil {
			return domain.IntegrationConnection{}, errors.New("凭据存储不可用")
		}
		if conn.SecretRef == "" {
			conn.SecretRef = "conn." + conn.ID + ".secret"
		}
		if err := s.secretStore.Set(conn.SecretRef, secretToStore); err != nil {
			return domain.IntegrationConnection{}, fmt.Errorf("更新连接凭据失败: %w", err)
		}
		conn.HasSecret = true
	}
	conn.UpdatedAt = time.Now().UTC()
	return store.UpdateConnection(ctx, conn)
}

// DeleteConnection 删除指定集成连接，同时级联清理该连接对应的外部执行记录（编排平台）及加密凭据。
func (s *Service) DeleteConnection(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	conn, err := store.GetConnection(ctx, id)
	if err != nil {
		return err
	}
	if err := store.DeleteConnection(ctx, id); err != nil {
		return err
	}
	if conn.Kind == "agent_orchestrator" {
		_ = store.DeleteExternalRunsByConnection(ctx, id)
	}
	if conn.SecretRef != "" && s.secretStore != nil {
		_ = s.secretStore.Delete(conn.SecretRef)
	}
	return nil
}

// ConnectionTestResult 封装集成连接连通性探测结果、远端身份标识及可选的状态列表（如工单系统状态白名单辅助）。
type ConnectionTestResult struct {
	OK        bool     `json:"ok"`
	Identity  string   `json:"identity,omitempty"`
	Error     string   `json:"error,omitempty"`
	CheckedAt string   `json:"checked_at"`
	Statuses  []string `json:"statuses,omitempty"`
}

// TestConnectionDraft 在不修改数据库和凭据库的前提下测试未保存连接参数的连通性；
// 若为外部工单系统连接，额外拉取可用状态列表辅助用户配置巡检白名单。
func (s *Service) TestConnectionDraft(ctx context.Context, in CreateConnectionInput) (ConnectionTestResult, error) {
	driver := strings.ToLower(strings.TrimSpace(in.Driver))
	kind, err := inferDriverKind(in.Kind, driver)
	if err != nil {
		return ConnectionTestResult{}, err
	}
	baseURL := normalizeDriverBaseURL(kind, driver, in.BaseURL)
	if baseURL == "" {
		return ConnectionTestResult{}, fmt.Errorf("%w: 服务地址不能为空", ErrValidation)
	}
	authType := strings.ToLower(strings.TrimSpace(in.AuthType))
	if authType == "" {
		if kind == "wiki_provider" {
			authType = "basic"
		} else {
			authType = "pat"
		}
	}
	if err := validateConnectionAuthType(kind, driver, authType); err != nil {
		return ConnectionTestResult{}, err
	}
	username := strings.TrimSpace(in.Username)
	rawSecret := strings.TrimSpace(in.Secret)
	nowStr := time.Now().UTC().Format(time.RFC3339)

	// When testing edits to an existing connection with blank secret, reuse its stored secret.
	var existingConn *domain.IntegrationConnection
	if strings.TrimSpace(in.ConnectionID) != "" {
		if store, _, err := s.requireStore(); err == nil {
			if c, err := store.GetConnection(ctx, strings.TrimSpace(in.ConnectionID)); err == nil {
				existingConn = &c
			}
		}
	}

	identity, _, statuses, terr := s.verifyConnectionDraft(ctx, kind, driver, baseURL, authType, username, rawSecret, existingConn, true)
	if terr != nil {
		return ConnectionTestResult{OK: false, Error: terr.Error(), CheckedAt: nowStr}, nil
	}
	return ConnectionTestResult{OK: true, Identity: identity, CheckedAt: nowStr, Statuses: statuses}, nil
}

// TestConnection 对已持久化连接执行实时连通性探活，并将检查时间与错误信息回写连接记录。
func (s *Service) TestConnection(ctx context.Context, id string) (ConnectionTestResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return ConnectionTestResult{}, err
	}
	conn, err := store.GetConnection(ctx, id)
	if err != nil {
		return ConnectionTestResult{}, err
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	var identity string
	var testErr error

	switch conn.Kind {
	case "code_host":
		client, cerr := s.openCodeHost(ctx, conn)
		if cerr != nil {
			testErr = cerr
		} else {
			identity, testErr = client.TestConnection(ctx)
		}
	case "issue_tracker":
		tracker, terr := s.buildIssueTracker(conn)
		if terr != nil {
			testErr = terr
		} else {
			identity, testErr = tracker.TestConnection(ctx)
		}
	case "agent_orchestrator":
		orch, oerr := s.buildOrchestrator(conn)
		if oerr != nil {
			testErr = oerr
		} else {
			identity, testErr = orch.TestConnection(ctx)
		}
	case "wiki_provider":
		wp, werr := s.buildWikiProvider(conn)
		if werr != nil {
			testErr = werr
		} else {
			identity, testErr = wp.TestConnection(ctx)
		}
	default:
		testErr = fmt.Errorf("不支持的连接类型 %q", conn.Kind)
	}

	conn.LastCheckedAt = nowStr
	conn.UpdatedAt = time.Now().UTC()
	if testErr != nil {
		conn.LastError = testErr.Error()
		_, _ = store.UpdateConnection(ctx, conn)
		return ConnectionTestResult{OK: false, Error: testErr.Error(), CheckedAt: nowStr}, nil
	}
	conn.LastError = ""
	_, _ = store.UpdateConnection(ctx, conn)
	return ConnectionTestResult{OK: true, Identity: identity, CheckedAt: nowStr}, nil
}

// --- Unified CodeHost & IssueTracker L2 Helpers ---

func validateConnectionAuthType(kind, driver, authType string) error {
	if err := components.ValidateDriverAuth(kind, driver, authType); err != nil {
		return fmt.Errorf("%w: %v", ErrValidation, err)
	}
	return nil
}

func (s *Service) resolveCodeHostEffectiveSecret(ctx context.Context, conn domain.IntegrationConnection, spec components.CodeHostDriverSpec) (string, error) {
	sec, _ := s.resolveSecret(conn.SecretRef)
	if conn.AuthType == "oauth_password" {
		if strings.TrimSpace(sec) == "" {
			return "", fmt.Errorf("%s OAuth2 会话不存在，请重新配置密码登录或改用 PAT", spec.Driver)
		}
		session, err := components.ParseOAuthSessionPayload(sec)
		if err != nil || session.AccessToken == "" {
			return "", fmt.Errorf("%s OAuth2 会话数据无效，请重新配置连接", spec.Driver)
		}
		// 预留 30 秒缓冲期主动使用 refresh_token 换取新访问令牌并回写加密存储，防止临界过期导致请求失败。
		if session.ExpiresAt > 0 && time.Now().Unix()+30 >= session.ExpiresAt {
			if session.RefreshToken == "" || spec.RefreshOAuthToken == nil {
				return "", fmt.Errorf("%s OAuth2 令牌已过期且无 refresh_token，请重新登录或改用 PAT", spec.Driver)
			}
			refreshed, rerr := spec.RefreshOAuthToken(ctx, conn.BaseURL, session.RefreshToken)
			if rerr != nil {
				return "", rerr
			}
			session = refreshed
			if enc, merr := session.MarshalString(); merr == nil && s.secretStore != nil && conn.SecretRef != "" {
				_ = s.secretStore.Set(conn.SecretRef, enc)
			}
		}
		return session.AccessToken, nil
	}
	return sec, nil
}

func (s *Service) openCodeHost(ctx context.Context, conn domain.IntegrationConnection) (components.CodeHost, error) {
	if conn.Kind != "code_host" {
		return nil, fmt.Errorf("%w: 该连接不是代码托管实例", ErrValidation)
	}
	spec, ok := components.GetCodeHostDriver(conn.Driver)
	if !ok {
		return nil, fmt.Errorf("%w: 不支持的代码托管驱动 %q", ErrValidation, conn.Driver)
	}
	sec, err := s.resolveCodeHostEffectiveSecret(ctx, conn, spec)
	if err != nil {
		return nil, err
	}
	return spec.NewClient(components.DriverConfig{
		ID:       conn.ID,
		Name:     conn.Name,
		BaseURL:  conn.BaseURL,
		AuthType: conn.AuthType,
		Username: conn.Username,
		Secret:   sec,
	}), nil
}

func (s *Service) getCodeHostConn(ctx context.Context, connID string) (domain.IntegrationConnection, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.IntegrationConnection{}, err
	}
	conn, err := store.GetConnection(ctx, connID)
	if err != nil {
		return domain.IntegrationConnection{}, err
	}
	if _, ok := components.GetCodeHostDriver(conn.Driver); conn.Kind != "code_host" || !ok {
		return conn, fmt.Errorf("%w: 该连接不是支持的代码托管实例 (%s)", ErrValidation, strings.Join(components.SupportedCodeHostDrivers(), "/"))
	}
	return conn, nil
}

// CodeHostProjects 查询指定代码托管连接下可见的项目/仓库列表（最多 500 条）。
func (s *Service) CodeHostProjects(ctx context.Context, connID, search string) ([]components.CodeHostProject, error) {
	conn, err := s.getCodeHostConn(ctx, connID)
	if err != nil {
		return nil, err
	}
	client, err := s.openCodeHost(ctx, conn)
	if err != nil {
		return nil, err
	}
	return client.ListProjects(ctx, search, 500)
}

// CodeHostMergeRequests 通过统一 CodeHost 契约查询指定连接的 MR/PR 列表。
func (s *Service) CodeHostMergeRequests(ctx context.Context, connID, project, scope, state, search string) ([]components.MergeRequest, error) {
	conn, err := s.getCodeHostConn(ctx, connID)
	if err != nil {
		return nil, err
	}
	client, err := s.openCodeHost(ctx, conn)
	if err != nil {
		return nil, err
	}
	return client.QueryMergeRequests(ctx, project, scope, state, search, 20)
}

// CodeHostRemoteCommits 拉取远端代码托管仓库指定分支的提交列表，优先使用连接级作者别名过滤，缺省回退全局 Git 配置。
func (s *Service) CodeHostRemoteCommits(ctx context.Context, connID, project, branch string) ([]components.RemoteCommit, error) {
	conn, err := s.getCodeHostConn(ctx, connID)
	if err != nil {
		return nil, err
	}
	authors := splitComma(conn.Options["author_aliases"])
	if len(authors) == 0 {
		authors = s.Config().Git.AuthorAliases
	}
	client, err := s.openCodeHost(ctx, conn)
	if err != nil {
		return nil, err
	}
	return client.ListRemoteCommits(ctx, project, branch, authors)
}

// CodeHostBranches 查询远端仓库分支名列表，遵循连接配置的 branch_limit / branch_sort 策略（支持调用方覆盖上限，最高 1000）。
func (s *Service) CodeHostBranches(ctx context.Context, connID, project, search string, limitOverride int) ([]string, error) {
	conn, err := s.getCodeHostConn(ctx, connID)
	if err != nil {
		return nil, err
	}
	limit, sortMode := resolveCodeHostBranchPolicy(conn)
	if limitOverride > 0 {
		limit = limitOverride
		if limit > 1000 {
			limit = 1000
		}
	}
	client, err := s.openCodeHost(ctx, conn)
	if err != nil {
		return nil, err
	}
	items, err := client.QueryBranches(ctx, project, components.BranchQueryOptions{
		Limit:  limit,
		Sort:   sortMode,
		Search: search,
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, b := range items {
		out = append(out, b.Name)
	}
	return out, nil
}

// --- IssueTracker Remote Queries & Local Followups ---

// JiraIssueWithFollowup 在通用工单条目基础上叠加本地跟进态（active/paused/pending_retest/verified）与备注原因。
type JiraIssueWithFollowup struct {
	components.IssueItem
	LocalState string `json:"local_state"`
	Reason     string `json:"reason"`
}

// IssueWithFollowup 是协议中性的工单跟进视图别名，等价于 JiraIssueWithFollowup。
type IssueWithFollowup = JiraIssueWithFollowup

// SearchIssues 通过通用 IssueTracker 契约检索外部工单，自动注入连接默认状态白名单与项目过滤，
// 同时被动刷新本地任务已关联同工单的 remote_links 状态，并合并本地跟进态返回。
func (s *Service) SearchIssues(ctx context.Context, connID string, q components.IssueQuery) ([]IssueWithFollowup, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	conn, err := store.GetConnection(ctx, connID)
	if err != nil {
		return nil, err
	}
	if conn.Kind != "issue_tracker" {
		return nil, fmt.Errorf("%w: 该连接不是外部工单系统实例", ErrValidation)
	}
	// Apply configurable default inspection status whitelist if caller did not specify statuses.
	if len(q.Statuses) == 0 {
		q.Statuses = splitComma(conn.Options["inspection_statuses"])
	}
	if strings.TrimSpace(q.ProjectKey) == "" {
		q.ProjectKey = strings.TrimSpace(conn.Options["default_project"])
	}

	tracker, err := s.buildIssueTracker(conn)
	if err != nil {
		return nil, err
	}
	issues, err := tracker.SearchIssues(ctx, q)
	if err != nil {
		return nil, err
	}

	followups, err := store.ListIssueFollowups(ctx, connID, "")
	if err != nil {
		return nil, err
	}
	byKey := map[string]domain.IssueFollowup{}
	for _, f := range followups {
		byKey[f.IssueKey] = f
	}

	nowSync := time.Now().UTC()
	out := make([]IssueWithFollowup, 0, len(issues))
	for _, item := range issues {
		// Passively keep any task remote_links for this issue up to date
		_, _ = store.UpdateRemoteLinkStateByKey(ctx, connID, "issue", item.Key, item.Title, item.Status, item.StatusCategory, item.WebURL, nowSync)
		localState := "active"
		reason := ""
		if f, ok := byKey[item.Key]; ok {
			localState = f.LocalState
			reason = f.Reason
		}
		out = append(out, IssueWithFollowup{
			IssueItem:  item,
			LocalState: localState,
			Reason:     reason,
		})
	}
	return out, nil
}

// JiraSearchIssues 为历史命名兼容别名，直接委托给通用 SearchIssues。
func (s *Service) JiraSearchIssues(ctx context.Context, connID string, q components.IssueQuery) ([]JiraIssueWithFollowup, error) {
	return s.SearchIssues(ctx, connID, q)
}

func (s *Service) buildIssueTracker(conn domain.IntegrationConnection) (components.IssueTracker, error) {
	if conn.Kind != "issue_tracker" {
		return nil, fmt.Errorf("%w: 该连接不是外部工单系统实例", ErrValidation)
	}
	spec, ok := components.GetIssueTrackerDriver(conn.Driver)
	if !ok {
		return nil, fmt.Errorf("%w: 不支持的工单系统驱动 %q", ErrValidation, conn.Driver)
	}
	sec, _ := s.resolveSecret(conn.SecretRef)
	return spec.NewClient(components.DriverConfig{
		ID:       conn.ID,
		Name:     conn.Name,
		BaseURL:  conn.BaseURL,
		AuthType: conn.AuthType,
		Username: conn.Username,
		Secret:   sec,
	}), nil
}

func extractIssueKeyFromInput(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Support pasting full issue URLs like http://host/browse/PROJ-123 or query ?selectedIssue=PROJ-123
	if strings.Contains(s, "://") {
		if idx := strings.LastIndex(s, "/browse/"); idx >= 0 {
			rest := s[idx+len("/browse/"):]
			for _, sep := range []string{"?", "#", "/", " ", "\t", "\n"} {
				if p := strings.Index(rest, sep); p >= 0 {
					rest = rest[:p]
				}
			}
			if rest != "" {
				return strings.ToUpper(strings.TrimSpace(rest))
			}
		}
	}
	// Strip surrounding punctuation or trailing notes when user pastes "PROJ-123 ..."
	fields := strings.Fields(s)
	if len(fields) > 0 {
		s = fields[0]
	}
	return strings.ToUpper(strings.Trim(s, "[]()【】,.，。"))
}

func (s *Service) resolveIssueTrackerConn(ctx context.Context, store *storage.Store, connID, rawInput string) (domain.IntegrationConnection, error) {
	if id := strings.TrimSpace(connID); id != "" {
		return store.GetConnection(ctx, id)
	}
	conns, err := store.ListConnections(ctx, "issue_tracker")
	if err != nil {
		return domain.IntegrationConnection{}, err
	}
	rawLower := strings.ToLower(strings.TrimSpace(rawInput))
	var firstEnabled *domain.IntegrationConnection
	for i := range conns {
		c := conns[i]
		if !c.Enabled {
			continue
		}
		if firstEnabled == nil {
			firstEnabled = &c
		}
		base := strings.TrimRight(strings.ToLower(strings.TrimSpace(c.BaseURL)), "/")
		if base != "" && strings.Contains(rawLower, base) {
			return c, nil
		}
	}
	if firstEnabled != nil {
		return *firstEnabled, nil
	}
	return domain.IntegrationConnection{}, fmt.Errorf("%w: 当前尚未启用外部工单系统连接", ErrValidation)
}

// GetIssueDetail 按工单号或完整工单 URL 拉取外部工单详情（描述、评论与附件列表），
// 并顺带刷新任务已关联同工单号的 remote_links 状态缓存。
func (s *Service) GetIssueDetail(ctx context.Context, connID, keyOrURL string) (components.IssueDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return components.IssueDetail{}, err
	}
	key := extractIssueKeyFromInput(keyOrURL)
	if key == "" {
		return components.IssueDetail{}, fmt.Errorf("%w: 请提供有效的工单号或工单链接", ErrValidation)
	}
	conn, err := s.resolveIssueTrackerConn(ctx, store, connID, keyOrURL)
	if err != nil {
		return components.IssueDetail{}, err
	}
	tracker, err := s.buildIssueTracker(conn)
	if err != nil {
		return components.IssueDetail{}, err
	}
	det, err := tracker.GetIssueDetail(ctx, key)
	if err != nil {
		return components.IssueDetail{}, err
	}
	det.ConnectionID = conn.ID
	_, _ = store.UpdateRemoteLinkStateByKey(ctx, conn.ID, "issue", det.Key, det.Title, det.Status, det.StatusCategory, det.WebURL, time.Now().UTC())
	return det, nil
}

// DownloadIssueAttachment 通过对应工单系统连接代理下载工单附件，受 maxBytes 大小上限约束。
func (s *Service) DownloadIssueAttachment(ctx context.Context, connID, contentURL string, maxBytes int64) ([]byte, string, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, "", err
	}
	conn, err := s.resolveIssueTrackerConn(ctx, store, connID, contentURL)
	if err != nil {
		return nil, "", err
	}
	tracker, err := s.buildIssueTracker(conn)
	if err != nil {
		return nil, "", err
	}
	return tracker.DownloadAttachment(ctx, contentURL, maxBytes)
}

// SetFollowupInput 定义设置工单本地跟进态与暂缓/复测说明的入参。
type SetFollowupInput struct {
	ConnectionID string `json:"connection_id"`
	IssueKey     string `json:"issue_key"`
	Title        string `json:"title"`
	WebURL       string `json:"web_url"`
	RemoteState  string `json:"remote_state"`
	LocalState   string `json:"local_state"` // "active" | "paused" | "pending_retest" | "verified"
	Reason       string `json:"reason"`
}

// SetIssueFollowup 幂等更新外部工单的本地跟进状态，并主动失效星轨工单缓存使 Ring 2 视图立即反映变化。
func (s *Service) SetIssueFollowup(ctx context.Context, in SetFollowupInput) (domain.IssueFollowup, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.IssueFollowup{}, err
	}
	key := strings.TrimSpace(in.IssueKey)
	if in.ConnectionID == "" || key == "" {
		return domain.IssueFollowup{}, fmt.Errorf("%w: connection_id 与 issue_key 不能为空", ErrValidation)
	}
	state := strings.TrimSpace(in.LocalState)
	switch state {
	case "active", "paused", "pending_retest", "verified":
	default:
		return domain.IssueFollowup{}, fmt.Errorf("%w: local_state 仅支持 active / paused / pending_retest / verified", ErrValidation)
	}
	now := time.Now().UTC()
	saved, err := store.UpsertIssueFollowup(ctx, domain.IssueFollowup{
		ID:           uuid.NewString(),
		ConnectionID: in.ConnectionID,
		IssueKey:     key,
		Title:        strings.TrimSpace(in.Title),
		WebURL:       strings.TrimSpace(in.WebURL),
		RemoteState:  strings.TrimSpace(in.RemoteState),
		LocalState:   state,
		Reason:       strings.TrimSpace(in.Reason),
		Revision:     strings.TrimSpace(in.RemoteState),
		UpdatedAt:    now,
		CreatedAt:    now,
	})
	if err == nil {
		s.invalidateOrbitIssuesCache()
	}
	return saved, err
}

// ListIssueFollowups 按连接与本地跟进状态查询已记录的工单跟进元数据。
func (s *Service) ListIssueFollowups(ctx context.Context, connID, localState string) ([]domain.IssueFollowup, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListIssueFollowups(ctx, strings.TrimSpace(connID), strings.TrimSpace(localState))
}

// --- Task Remote Links ---

// CreateRemoteLinkInput 定义为任务绑定外部工单、MR/PR 或 Wiki 文档链接的入参。
type CreateRemoteLinkInput struct {
	ConnectionID  string `json:"connection_id"`
	RemoteKind    string `json:"remote_kind"` // "issue" | "merge_request" | "wiki_page"
	RemoteKey     string `json:"remote_key"`
	Title         string `json:"title"`
	RemoteState   string `json:"remote_state"`
	StateCategory string `json:"state_category"`
	WebURL        string `json:"web_url"`
}

func normalizeMRStateCategory(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "opened", "open":
		return "in_progress"
	case "merged", "closed":
		return "done"
	default:
		return ""
	}
}

// LinkRemote 为任务幂等关联外部工单、MR/PR 或 Wiki 页面；
// 关联 wiki_page 时会实时向 WikiProvider 反查页面规范键（SPACE#PageID）、标题与版本号。
func (s *Service) LinkRemote(ctx context.Context, taskID string, in CreateRemoteLinkInput) (domain.RemoteLink, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.RemoteLink{}, err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return domain.RemoteLink{}, err
	}
	if in.RemoteKind != "issue" && in.RemoteKind != "merge_request" && in.RemoteKind != "wiki_page" {
		return domain.RemoteLink{}, fmt.Errorf("%w: remote_kind 仅支持 issue、merge_request 或 wiki_page", ErrValidation)
	}
	connID := strings.TrimSpace(in.ConnectionID)
	remoteKey := strings.TrimSpace(in.RemoteKey)
	title := strings.TrimSpace(in.Title)
	remoteState := strings.TrimSpace(in.RemoteState)
	webURL := strings.TrimSpace(in.WebURL)
	cat := strings.TrimSpace(in.StateCategory)

	if in.RemoteKind == "wiki_page" {
		pageRef := remoteKey
		if pageRef == "" {
			pageRef = webURL
		}
		if pageRef == "" {
			return domain.RemoteLink{}, fmt.Errorf("%w: 关联 Wiki 文档需提供页面 ID 或链接", ErrValidation)
		}
		conn, wp, werr := s.resolveWikiProvider(ctx, connID)
		if werr != nil {
			return domain.RemoteLink{}, werr
		}
		connID = conn.ID
		page, perr := wp.GetPage(ctx, pageRef)
		if perr != nil {
			return domain.RemoteLink{}, fmt.Errorf("%w: 读取 Wiki 页面失败：%v", ErrValidation, perr)
		}
		if page.SpaceKey != "" {
			remoteKey = page.SpaceKey + "#" + page.PageID
		} else {
			remoteKey = page.PageID
		}
		if title == "" {
			title = page.Title
		}
		if page.Version > 0 {
			remoteState = fmt.Sprintf("v%d", page.Version)
		}
		if page.WebURL != "" {
			webURL = page.WebURL
		}
		if cat == "" {
			cat = "doc"
		}
	} else {
		if connID == "" || remoteKey == "" {
			return domain.RemoteLink{}, fmt.Errorf("%w: connection_id 与 remote_key 不能为空", ErrValidation)
		}
		if cat == "" && in.RemoteKind == "merge_request" {
			cat = normalizeMRStateCategory(remoteState)
		}
	}
	now := time.Now().UTC()
	return store.UpsertRemoteLink(ctx, domain.RemoteLink{
		ID:            uuid.NewString(),
		TaskID:        taskID,
		ConnectionID:  connID,
		RemoteKind:    in.RemoteKind,
		RemoteKey:     remoteKey,
		Title:         title,
		RemoteState:   remoteState,
		StateCategory: cat,
		WebURL:        webURL,
		SyncedAt:      now,
		CreatedAt:     now,
	})
}

// UnlinkRemote 解除任务与指定远端链接的关联。
func (s *Service) UnlinkRemote(ctx context.Context, taskID, linkID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteRemoteLink(ctx, taskID, linkID)
}

// TaskRemoteSyncResult 汇总单任务远端链接同步后的最新列表及工单/MR/Wiki 更新与发现计数。
type TaskRemoteSyncResult struct {
	RemoteLinks   []domain.RemoteLink `json:"remote_links"`
	IssuesUpdated int                 `json:"issues_updated"`
	MRsUpdated    int                 `json:"mrs_updated"`
	MRsDiscovered int                 `json:"mrs_discovered"`
	WikisUpdated  int                 `json:"wikis_updated"`
	Warnings      []string            `json:"warnings,omitempty"`
}

func isGenericBaseBranch(branch, repoDefault string) bool {
	return isPublicOrBaseBranch(branch, repoDefault)
}

// SyncTaskRemoteLinks 手动全量刷新任务已关联工单、MR/PR 与 Wiki 页面的最新远端状态，
// 并在 discoverMRs=true 时按任务已绑定的特性分支自动发现本人创建的 MR/PR。
func (s *Service) SyncTaskRemoteLinks(ctx context.Context, taskID string, discoverMRs bool) (TaskRemoteSyncResult, error) {
	return s.syncTaskRemoteLinks(ctx, taskID, discoverMRs, false)
}

func isTerminalRemoteLink(rl domain.RemoteLink) bool {
	cat := strings.ToLower(strings.TrimSpace(rl.StateCategory))
	st := strings.ToLower(strings.TrimSpace(rl.RemoteState))
	switch rl.RemoteKind {
	case "issue":
		return cat == "done"
	case "merge_request":
		return cat == "done" || st == "merged" || st == "closed"
	default:
		return false
	}
}

func (s *Service) syncTaskRemoteLinks(ctx context.Context, taskID string, discoverMRs bool, periodic bool) (TaskRemoteSyncResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return TaskRemoteSyncResult{}, err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return TaskRemoteSyncResult{}, err
	}
	links, err := store.ListRemoteLinks(ctx, taskID)
	if err != nil {
		return TaskRemoteSyncResult{}, err
	}
	repos, _ := store.ListRepoBindings(ctx, taskID)
	allConns, _ := store.ListConnections(ctx, "")
	connByID := map[string]domain.IntegrationConnection{}
	var codeHostConns []domain.IntegrationConnection
	for _, c := range allConns {
		connByID[c.ID] = c
		if c.Enabled && c.Kind == "code_host" {
			codeHostConns = append(codeHostConns, c)
		}
	}

	res := TaskRemoteSyncResult{}
	existingMRKeys := map[string]bool{}
	now := time.Now().UTC()

	// 1. Refresh existing linked issues & MRs (bounded concurrency; periodic cycles apply TTL to settled terminal items)
	var (
		resMu sync.Mutex
		wg    sync.WaitGroup
		sem   = make(chan struct{}, 4)
	)
	for _, rl := range links {
		if rl.RemoteKind == "merge_request" {
			existingMRKeys[strings.ToUpper(rl.ConnectionID+"|"+rl.RemoteKey)] = true
		}
		// 定时轮询模式下对已终态工单/MR 与低频变更的 Wiki 文档施加刷新冷却，降低远端 API 压力；手动同步始终直查。
		if periodic && !rl.SyncedAt.IsZero() {
			if isTerminalRemoteLink(rl) && time.Since(rl.SyncedAt) < terminalLinkRefreshTTL {
				continue
			}
			if rl.RemoteKind == "wiki_page" && time.Since(rl.SyncedAt) < wikiLinkRefreshTTL {
				continue
			}
		}
		if ctx.Err() != nil {
			break
		}
		rlCopy := rl
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			itemCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			switch rlCopy.RemoteKind {
			case "issue":
				det, derr := s.GetIssueDetail(itemCtx, rlCopy.ConnectionID, rlCopy.RemoteKey)
				if derr != nil {
					resMu.Lock()
					res.Warnings = append(res.Warnings, fmt.Sprintf("刷新工单 %s 失败: %v", rlCopy.RemoteKey, derr))
					resMu.Unlock()
				} else {
					newTitle := strings.TrimSpace(det.Title)
					if newTitle == "" {
						newTitle = rlCopy.Title
					}
					newState := strings.TrimSpace(det.Status)
					if newState == "" {
						newState = rlCopy.RemoteState
					}
					newURL := strings.TrimSpace(det.WebURL)
					if newURL == "" {
						newURL = rlCopy.WebURL
					}
					newCat := strings.TrimSpace(det.StatusCategory)
					if newCat == "" {
						newCat = rlCopy.StateCategory
					}
					if _, uerr := store.UpsertRemoteLink(ctx, domain.RemoteLink{
						ID:            rlCopy.ID,
						TaskID:        taskID,
						ConnectionID:  rlCopy.ConnectionID,
						RemoteKind:    "issue",
						RemoteKey:     rlCopy.RemoteKey,
						Title:         newTitle,
						RemoteState:   newState,
						StateCategory: newCat,
						WebURL:        newURL,
						SyncedAt:      now,
						CreatedAt:     rlCopy.CreatedAt,
					}); uerr == nil {
						if newState != rlCopy.RemoteState || newTitle != rlCopy.Title {
							resMu.Lock()
							res.IssuesUpdated++
							resMu.Unlock()
						}
					}
				}
			case "merge_request":
				conn, ok := connByID[rlCopy.ConnectionID]
				if !ok || !conn.Enabled {
					return
				}
				mr, merr := s.fetchSingleCodeHostMR(itemCtx, conn, rlCopy.RemoteKey, rlCopy.WebURL)
				if merr != nil {
					resMu.Lock()
					res.Warnings = append(res.Warnings, fmt.Sprintf("刷新 MR %s 失败: %v", rlCopy.RemoteKey, merr))
					resMu.Unlock()
				} else if mr != nil {
					newTitle := strings.TrimSpace(mr.Title)
					if newTitle == "" {
						newTitle = rlCopy.Title
					}
					newState := strings.TrimSpace(mr.State)
					if newState == "" {
						newState = rlCopy.RemoteState
					}
					newURL := strings.TrimSpace(mr.WebURL)
					if newURL == "" {
						newURL = rlCopy.WebURL
					}
					if _, uerr := store.UpsertRemoteLink(ctx, domain.RemoteLink{
						ID:            rlCopy.ID,
						TaskID:        taskID,
						ConnectionID:  rlCopy.ConnectionID,
						RemoteKind:    "merge_request",
						RemoteKey:     rlCopy.RemoteKey,
						Title:         newTitle,
						RemoteState:   newState,
						StateCategory: normalizeMRStateCategory(newState),
						WebURL:        newURL,
						SyncedAt:      now,
						CreatedAt:     rlCopy.CreatedAt,
					}); uerr == nil {
						if newState != rlCopy.RemoteState || newTitle != rlCopy.Title {
							resMu.Lock()
							res.MRsUpdated++
							resMu.Unlock()
						}
					}
				}
			case "wiki_page":
				pageRef := extractWikiPageRef(rlCopy.RemoteKey, rlCopy.WebURL)
				page, perr := s.GetWikiPage(itemCtx, rlCopy.ConnectionID, pageRef)
				if perr != nil {
					resMu.Lock()
					res.Warnings = append(res.Warnings, fmt.Sprintf("刷新 Wiki 文档 %s 失败: %v", rlCopy.RemoteKey, perr))
					resMu.Unlock()
				} else {
					newTitle := strings.TrimSpace(page.Title)
					if newTitle == "" {
						newTitle = rlCopy.Title
					}
					newState := rlCopy.RemoteState
					if page.Version > 0 {
						newState = fmt.Sprintf("v%d", page.Version)
					}
					newURL := strings.TrimSpace(page.WebURL)
					if newURL == "" {
						newURL = rlCopy.WebURL
					}
					if _, uerr := store.UpsertRemoteLink(ctx, domain.RemoteLink{
						ID:            rlCopy.ID,
						TaskID:        taskID,
						ConnectionID:  rlCopy.ConnectionID,
						RemoteKind:    "wiki_page",
						RemoteKey:     rlCopy.RemoteKey,
						Title:         newTitle,
						RemoteState:   newState,
						StateCategory: "doc",
						WebURL:        newURL,
						SyncedAt:      now,
						CreatedAt:     rlCopy.CreatedAt,
					}); uerr == nil {
						if newState != rlCopy.RemoteState || newTitle != rlCopy.Title {
							resMu.Lock()
							res.WikisUpdated++
							resMu.Unlock()
						}
					}
				}
			}
		}()
	}
	wg.Wait()

	// 2. Discover MRs/PRs from bound repo branches
	if discoverMRs && len(repos) > 0 && len(codeHostConns) > 0 {
		wsRepos, _ := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})
		wsByName := map[string][]domain.WorkspaceRepo{}
		for _, wr := range wsRepos {
			k := strings.ToLower(strings.TrimSpace(wr.Name))
			if k != "" {
				wsByName[k] = append(wsByName[k], wr)
			}
		}
		seenBranchQuery := map[string]bool{}
		for _, rb := range repos {
			br := strings.TrimSpace(rb.BranchName)
			if br == "" {
				continue
			}
			// Match workspace repo metadata for project path, default branch & connection
			var matchedWR *domain.WorkspaceRepo
			if list := wsByName[strings.ToLower(strings.TrimSpace(rb.RepoName))]; len(list) > 0 {
				for idx := range list {
					if list[idx].SourceMode == "remote_host" {
						matchedWR = &list[idx]
						break
					}
				}
				if matchedWR == nil {
					matchedWR = &list[0]
				}
			}
			defaultBr := ""
			if matchedWR != nil {
				defaultBr = matchedWR.DefaultBranch
			}
			if isGenericBaseBranch(br, defaultBr) {
				continue
			}

			// Determine candidate code_host connection(s) and project hint
			projectHint := strings.TrimSpace(rb.RemoteURL)
			var targetConns []domain.IntegrationConnection
			if matchedWR != nil {
				if matchedWR.SourceMode == "remote_host" && strings.Contains(matchedWR.RepoPath, "/") {
					projectHint = matchedWR.RepoPath
				} else if projectHint == "" {
					if strings.TrimSpace(matchedWR.RemoteURL) != "" {
						projectHint = strings.TrimSpace(matchedWR.RemoteURL)
					} else {
						projectHint = strings.TrimSpace(matchedWR.WebURL)
					}
				}
				if matchedWR.ConnectionID != "" {
					if c, ok := connByID[matchedWR.ConnectionID]; ok && c.Enabled && c.Kind == "code_host" {
						targetConns = []domain.IntegrationConnection{c}
					}
				}
			}
			if projectHint == "" {
				projectHint = strings.TrimSpace(rb.RepoName)
			}
			if len(targetConns) == 0 && strings.Contains(strings.ToLower(projectHint), "://") {
				for _, c := range codeHostConns {
					if u, err := url.Parse(c.BaseURL); err == nil && u.Host != "" && strings.Contains(strings.ToLower(projectHint), strings.ToLower(u.Host)) {
						targetConns = []domain.IntegrationConnection{c}
						break
					}
				}
			}
			if len(targetConns) == 0 {
				targetConns = codeHostConns
			}

			for _, conn := range targetConns {
				qKey := conn.ID + "|" + strings.ToLower(projectHint) + "|" + br
				if seenBranchQuery[qKey] {
					continue
				}
				seenBranchQuery[qKey] = true

				mrDiscKey := "mr_disc|" + taskID + "|" + qKey
				if periodic && s.isAutoLinkSettled(mrDiscKey, terminalBranchCommitCooldownTTL) {
					continue
				}

				itemCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				mrs, merr := s.listCodeHostMRsByBranch(itemCtx, conn, projectHint, br)
				cancel()
				if merr != nil {
					continue
				}
				curUser, hasCurUser := s.resolveCodeHostCurrentUser(ctx, conn)
				selfMRTotal := 0
				selfMRTerminal := 0
				for _, mr := range mrs {
					// 严格仅限本人门禁：MR 返回作者信息时，必须与当前 Token 认证身份或个人别名匹配才允许自动关联。
					if strings.TrimSpace(mr.AuthorUsername) != "" || strings.TrimSpace(mr.AuthorName) != "" {
						if !hasCurUser || !matchesCodeHostIdentity(curUser, conn.Username, cfg.Git.AuthorAliases, mr.AuthorUsername, mr.AuthorName) {
							continue
						}
					}
					selfMRTotal++
					stLow := strings.ToLower(strings.TrimSpace(mr.State))
					if stLow == "merged" || stLow == "closed" {
						selfMRTerminal++
					}
					rk := strings.TrimSpace(mr.ID)
					if rk == "" {
						continue
					}
					if !strings.Contains(rk, "!") && !strings.Contains(rk, "#") {
						rk = "!" + rk
					}
					mapKey := strings.ToUpper(conn.ID + "|" + rk)
					isNew := !existingMRKeys[mapKey]
					if _, uerr := store.UpsertRemoteLink(ctx, domain.RemoteLink{
						ID:            uuid.NewString(),
						TaskID:        taskID,
						ConnectionID:  conn.ID,
						RemoteKind:    "merge_request",
						RemoteKey:     rk,
						Title:         strings.TrimSpace(mr.Title),
						RemoteState:   strings.TrimSpace(mr.State),
						StateCategory: normalizeMRStateCategory(mr.State),
						WebURL:        strings.TrimSpace(mr.WebURL),
						SyncedAt:      now,
						CreatedAt:     now,
					}); uerr == nil {
						existingMRKeys[mapKey] = true
						if isNew {
							res.MRsDiscovered++
						} else {
							res.MRsUpdated++
						}
					}
				}
				if selfMRTotal > 0 && selfMRTerminal == selfMRTotal {
					s.markAutoLinkSettled(mrDiscKey)
				}
				if len(mrs) > 0 {
					break
				}
			}
		}
	}

	refreshed, err := store.ListRemoteLinks(ctx, taskID)
	if err != nil {
		return res, err
	}
	res.RemoteLinks = refreshed
	return res, nil
}

func (s *Service) listCodeHostMRsByBranch(ctx context.Context, conn domain.IntegrationConnection, project, branch string) ([]components.MergeRequest, error) {
	client, err := s.openCodeHost(ctx, conn)
	if err != nil {
		return nil, err
	}
	return client.ListMergeRequestsByBranch(ctx, project, branch)
}

func (s *Service) fetchSingleCodeHostMR(ctx context.Context, conn domain.IntegrationConnection, remoteKey, webURL string) (*components.MergeRequest, error) {
	client, err := s.openCodeHost(ctx, conn)
	if err != nil {
		return nil, err
	}
	return client.GetMergeRequestByKeyOrURL(ctx, remoteKey, webURL)
}

// --- Generic Knowledge Bases (Local Dir & Remote Git + FTS5) ---

// CreateKnowledgeBaseInput 定义创建知识库的入参；支持 local_dir、remote_git 与 wiki 三类来源。
type CreateKnowledgeBaseInput struct {
	Name       string `json:"name"`
	SourceType string `json:"source_type"` // "local_dir" | "remote_git" | "wiki"
	Location   string `json:"location"`
	Branch     string `json:"branch"`
	Secret     string `json:"secret"`
	ReadOnly   bool   `json:"readonly"`
}

// ListKnowledgeBases 返回所有已配置的知识库列表。
func (s *Service) ListKnowledgeBases(ctx context.Context) ([]domain.KnowledgeBase, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListKnowledgeBases(ctx)
}

// CreateKnowledgeBase 创建知识库记录，为 remote_git/wiki 分配独立镜像目录并在创建后立即触发首次同步建索引。
// 若数据库创建失败会回滚删除已写入的加密凭据。
func (s *Service) CreateKnowledgeBase(ctx context.Context, in CreateKnowledgeBaseInput) (domain.KnowledgeBase, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.KnowledgeBase{}, err
	}
	name := strings.TrimSpace(in.Name)
	srcType := strings.TrimSpace(in.SourceType)
	loc := strings.TrimSpace(in.Location)
	if name == "" || loc == "" {
		return domain.KnowledgeBase{}, fmt.Errorf("%w: 知识库名称与路径/仓库地址不能为空", ErrValidation)
	}
	if srcType != "local_dir" && srcType != "remote_git" && srcType != "wiki" {
		return domain.KnowledgeBase{}, fmt.Errorf("%w: source_type 仅支持 local_dir、remote_git 或 wiki", ErrValidation)
	}
	if srcType == "wiki" {
		conn, cerr := store.GetConnection(ctx, loc)
		if cerr != nil || conn.Kind != "wiki_provider" {
			return domain.KnowledgeBase{}, fmt.Errorf("%w: 请选择已配置的 Wiki 连接", ErrValidation)
		}
		spaceKey, rootPageID := parseWikiKBSpec(in.Branch)
		if spaceKey == "" && rootPageID == "" {
			return domain.KnowledgeBase{}, fmt.Errorf("%w: Wiki 知识库需填写空间标识（Space Key）或父页面 ID", ErrValidation)
		}
	}

	id := uuid.NewString()
	secretRef := ""
	if rawSec := strings.TrimSpace(in.Secret); rawSec != "" {
		if s.secretStore == nil {
			return domain.KnowledgeBase{}, errors.New("凭据存储不可用")
		}
		secretRef = "kb." + id + ".secret"
		if err := s.secretStore.Set(secretRef, rawSec); err != nil {
			return domain.KnowledgeBase{}, fmt.Errorf("保存知识库凭据失败: %w", err)
		}
	}

	readonly := in.ReadOnly
	mirrorDir := ""
	if srcType == "remote_git" || srcType == "wiki" {
		mirrorDir = filepath.Join(cfg.Storage.DataDir, "kb-mirrors", id)
	}

	now := time.Now().UTC()
	kb, err := store.CreateKnowledgeBase(ctx, domain.KnowledgeBase{
		ID:         id,
		Name:       name,
		SourceType: srcType,
		Location:   loc,
		Branch:     strings.TrimSpace(in.Branch),
		SecretRef:  secretRef,
		HasSecret:  secretRef != "",
		ReadOnly:   readonly,
		MirrorDir:  mirrorDir,
		CreatedAt:  now,
		UpdatedAt:  now,
	})
	if err != nil {
		if secretRef != "" && s.secretStore != nil {
			_ = s.secretStore.Delete(secretRef)
		}
		return domain.KnowledgeBase{}, err
	}

	// Perform initial sync/indexing right away so user sees real feedback immediately.
	synced, _ := s.SyncKnowledgeBase(ctx, kb.ID)
	if synced.ID != "" {
		return synced, nil
	}
	return store.GetKnowledgeBase(ctx, kb.ID)
}

// SyncKnowledgeBase 拉取远端 Git/Wiki 最新快照（local_dir 直接扫描磁盘），重建 SQLite FTS5 文档索引，
// 并在该知识库被绑定为工作流模板真源时自动级联同步工作流模板。
func (s *Service) SyncKnowledgeBase(ctx context.Context, kbID string) (domain.KnowledgeBase, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.KnowledgeBase{}, err
	}
	kb, err := store.GetKnowledgeBase(ctx, kbID)
	if err != nil {
		return domain.KnowledgeBase{}, err
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	commitSHA := kb.LastCommitSHA
	if kb.SourceType == "remote_git" {
		sec, _ := s.resolveSecret(kb.SecretRef)
		sha, syncErr := knowledge.SyncRemoteGit(ctx, kb, sec)
		if syncErr != nil {
			_ = store.UpdateKnowledgeBaseSync(ctx, kb.ID, commitSHA, nowStr, syncErr.Error())
			return store.GetKnowledgeBase(ctx, kb.ID)
		}
		commitSHA = sha
	} else if kb.SourceType == "wiki" {
		rev, syncErr := s.syncWikiKnowledgeBase(ctx, kb)
		if syncErr != nil {
			_ = store.UpdateKnowledgeBaseSync(ctx, kb.ID, commitSHA, nowStr, syncErr.Error())
			return store.GetKnowledgeBase(ctx, kb.ID)
		}
		commitSHA = rev
	}

	docs, scanErr := knowledge.ScanDocs(kb.ID, knowledge.RootDir(kb))
	if scanErr != nil {
		_ = store.UpdateKnowledgeBaseSync(ctx, kb.ID, commitSHA, nowStr, scanErr.Error())
		return store.GetKnowledgeBase(ctx, kb.ID)
	}
	if err := store.ReplaceKnowledgeDocs(ctx, kb.ID, docs); err != nil {
		_ = store.UpdateKnowledgeBaseSync(ctx, kb.ID, commitSHA, nowStr, err.Error())
		return store.GetKnowledgeBase(ctx, kb.ID)
	}
	_ = store.UpdateKnowledgeBaseSync(ctx, kb.ID, commitSHA, nowStr, "")
	syncedKB, gerr := store.GetKnowledgeBase(ctx, kb.ID)
	if gerr == nil {
		cfg := s.Config()
		if cfg.WorkflowTemplateSync.Enabled && strings.TrimSpace(cfg.WorkflowTemplateSync.KnowledgeBaseID) == kb.ID {
			if _, werr := s.SyncWorkflowTemplatesFromKB(ctx, false); werr != nil {
				log.Printf("[workflow_kb_sync] auto sync after kb=%s err: %v", kb.ID, werr)
			}
		}
	}
	return syncedKB, gerr
}

// DeleteKnowledgeBase 删除知识库元数据与 FTS5 索引，同时清理其加密凭据及 remote_git 本地镜像目录
// （保留用户自有 local_dir 原始目录不被误删）。
func (s *Service) DeleteKnowledgeBase(ctx context.Context, kbID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	kb, err := store.GetKnowledgeBase(ctx, kbID)
	if err != nil {
		return err
	}
	if err := store.DeleteKnowledgeBase(ctx, kbID); err != nil {
		return err
	}
	if kb.SecretRef != "" && s.secretStore != nil {
		_ = s.secretStore.Delete(kb.SecretRef)
	}
	if kb.SourceType == "remote_git" && kb.MirrorDir != "" {
		_ = os.RemoveAll(kb.MirrorDir)
	}
	return nil
}

// ListKnowledgeDocs 返回指定知识库已建索引的文档目录清单。
func (s *Service) ListKnowledgeDocs(ctx context.Context, kbID string) ([]domain.KnowledgeDoc, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListKnowledgeDocs(ctx, kbID)
}

// ReadKnowledgeDoc 读取知识库中指定相对路径文档的正文内容与元数据。
func (s *Service) ReadKnowledgeDoc(ctx context.Context, kbID, relPath string) (domain.KnowledgeDocContent, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.KnowledgeDocContent{}, err
	}
	kb, err := store.GetKnowledgeBase(ctx, kbID)
	if err != nil {
		return domain.KnowledgeDocContent{}, err
	}
	doc, err := knowledge.ReadDoc(kb, relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return domain.KnowledgeDocContent{}, fmt.Errorf("%w: 文档不存在", storage.ErrNotFound)
		}
		return domain.KnowledgeDocContent{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	return doc, nil
}

// SaveKnowledgeDoc 保存知识库文档并更新 FTS5 索引；只读知识库与 Wiki 知识库拒绝通过此通用写接口修改
// （Wiki 必须走带版本乐观锁与宏保护的专用更新接口）。remote_git 类型会自动提交并推送远端。
func (s *Service) SaveKnowledgeDoc(ctx context.Context, kbID, relPath, content string) (domain.KnowledgeDocContent, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.KnowledgeDocContent{}, err
	}
	kb, err := store.GetKnowledgeBase(ctx, kbID)
	if err != nil {
		return domain.KnowledgeDocContent{}, err
	}
	if kb.ReadOnly {
		return domain.KnowledgeDocContent{}, fmt.Errorf("%w: 当前知识库为只读模式，不允许写入", ErrValidation)
	}
	if kb.SourceType == "wiki" {
		return domain.KnowledgeDocContent{}, fmt.Errorf("%w: Wiki 知识库文档请使用 Wiki 专用更新接口保存（带版本号乐观锁与复杂宏保护）", ErrValidation)
	}

	if kb.SourceType == "remote_git" {
		sec, _ := s.resolveSecret(kb.SecretRef)
		authorName, authorEmail := resolveGitAuthor(cfg.Git.AuthorAliases)
		res, err := knowledge.WriteAndPushRemoteGit(ctx, kb, relPath, content, sec, authorName, authorEmail)
		if err != nil {
			return domain.KnowledgeDocContent{}, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		nowStr := time.Now().UTC().Format(time.RFC3339)
		// 若推送前拉取到了远端新提交，需全量重扫文档索引以防其他人的远端变更漏建索引。
		if res.PulledRemote {
			if docs, scanErr := knowledge.ScanDocs(kb.ID, knowledge.RootDir(kb)); scanErr == nil {
				_ = store.ReplaceKnowledgeDocs(ctx, kb.ID, docs)
			}
		} else {
			if err := store.UpsertKnowledgeDoc(ctx, res.Doc); err != nil {
				return domain.KnowledgeDocContent{}, err
			}
		}
		_ = store.UpdateKnowledgeBaseSync(ctx, kb.ID, res.CommitSHA, nowStr, "")
		return domain.KnowledgeDocContent{Doc: res.Doc.Doc, Content: content}, nil
	}

	indexed, err := knowledge.WriteDoc(kb, relPath, content)
	if err != nil {
		return domain.KnowledgeDocContent{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	if err := store.UpsertKnowledgeDoc(ctx, indexed); err != nil {
		return domain.KnowledgeDocContent{}, err
	}
	return domain.KnowledgeDocContent{Doc: indexed.Doc, Content: content}, nil
}

// DeleteKnowledgeDoc 删除知识库中的指定文档并同步移除索引；严禁对只读知识库或远端 Wiki 执行删除。
func (s *Service) DeleteKnowledgeDoc(ctx context.Context, kbID, relPath string) error {
	store, cfg, err := s.requireStore()
	if err != nil {
		return err
	}
	kb, err := store.GetKnowledgeBase(ctx, kbID)
	if err != nil {
		return err
	}
	if kb.ReadOnly {
		return fmt.Errorf("%w: 当前知识库为只读模式，不允许删除", ErrValidation)
	}
	if kb.SourceType == "wiki" {
		return fmt.Errorf("%w: 为防误删团队文档，Lagrangian 不支持通过知识库删除远端 Wiki 页面", ErrValidation)
	}

	if kb.SourceType == "remote_git" {
		sec, _ := s.resolveSecret(kb.SecretRef)
		authorName, authorEmail := resolveGitAuthor(cfg.Git.AuthorAliases)
		res, err := knowledge.DeleteAndPushRemoteGit(ctx, kb, relPath, sec, authorName, authorEmail)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("%w: 文档不存在", storage.ErrNotFound)
			}
			return fmt.Errorf("%w: %v", ErrValidation, err)
		}
		nowStr := time.Now().UTC().Format(time.RFC3339)
		// 若推送前拉取到了远端新提交，需全量重扫文档索引以防其他人的远端变更漏建索引。
		if res.PulledRemote {
			if docs, scanErr := knowledge.ScanDocs(kb.ID, knowledge.RootDir(kb)); scanErr == nil {
				_ = store.ReplaceKnowledgeDocs(ctx, kb.ID, docs)
			}
		} else {
			if err := store.DeleteKnowledgeDoc(ctx, kb.ID, res.Doc.Doc.RelPath); err != nil {
				return err
			}
		}
		_ = store.UpdateKnowledgeBaseSync(ctx, kb.ID, res.CommitSHA, nowStr, "")
		return nil
	}

	cleanRel, err := knowledge.DeleteDoc(kb, relPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: 文档不存在", storage.ErrNotFound)
		}
		return fmt.Errorf("%w: %v", ErrValidation, err)
	}
	return store.DeleteKnowledgeDoc(ctx, kb.ID, cleanRel)
}

func resolveGitAuthor(aliases []string) (name, email string) {
	for _, a := range aliases {
		t := strings.TrimSpace(a)
		if t == "" {
			continue
		}
		if strings.Contains(t, "@") {
			if email == "" {
				email = t
			}
		} else if name == "" {
			name = t
		}
	}
	if name == "" {
		name = "Lagrangian"
	}
	if email == "" {
		email = "lagrangian@local"
	}
	return name, email
}

// SearchKnowledge 通过 SQLite FTS5 在指定或全部知识库中执行全文检索。
func (s *Service) SearchKnowledge(ctx context.Context, query, kbID string, limit int) ([]domain.KnowledgeSearchHit, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.SearchKnowledge(ctx, query, strings.TrimSpace(kbID), limit)
}

// KnowledgeGraph 解析知识库内文档间的双向链接与引用关系，生成知识图谱节点与边。
func (s *Service) KnowledgeGraph(ctx context.Context, kbID string) (domain.KnowledgeGraph, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.KnowledgeGraph{}, err
	}
	kb, err := store.GetKnowledgeBase(ctx, kbID)
	if err != nil {
		return domain.KnowledgeGraph{}, err
	}
	docs, err := store.ListKnowledgeDocBodies(ctx, kbID)
	if err != nil {
		return domain.KnowledgeGraph{}, err
	}
	return knowledge.BuildGraph(kb, docs), nil
}

// --- Helpers ---

func (s *Service) resolveSecret(ref string) (string, error) {
	if ref == "" || s.secretStore == nil {
		return "", nil
	}
	val, err := s.secretStore.Get(ref)
	if errors.Is(err, secrets.ErrNotFound) {
		return "", nil
	}
	return val, err
}

func splitComma(raw string) []string {
	raw = strings.ReplaceAll(raw, "，", ",")
	raw = strings.ReplaceAll(raw, "\n", ",")
	parts := strings.Split(raw, ",")
	return cleanStrings(parts)
}

// livePhase2Statuses 将静态组件注册表快照与数据库中的实时集成连接、知识库状态合并，
// 当存在真实连接或知识库实例时隐藏对应的 ":unconfigured" 占位节点。
func (s *Service) livePhase2Statuses(ctx context.Context) []components.Status {
	base := s.registry.Snapshot(ctx)
	store, _, err := s.requireStore()
	if err != nil {
		return base
	}
	conns, _ := store.ListConnections(ctx, "")
	kbs, _ := store.ListKnowledgeBases(ctx)
	now := time.Now().UTC()

	hasCodeHostConn := false
	hasIssueConn := false
	for _, c := range conns {
		if c.Kind == "code_host" {
			hasCodeHostConn = true
		}
		if c.Kind == "issue_tracker" {
			hasIssueConn = true
		}
	}

	out := make([]components.Status, 0, len(base)+len(conns)+len(kbs))
	for _, st := range base {
		// Replace placeholder unconfigured entries when live DB instances exist.
		if st.Kind == components.KindIssueTracker && hasIssueConn && strings.HasSuffix(st.ID, ":unconfigured") {
			continue
		}
		if st.Kind == components.KindKnowledgeBase && len(kbs) > 0 && strings.HasSuffix(st.ID, ":unconfigured") {
			continue
		}
		if st.Kind == components.KindCodeHost && hasCodeHostConn && st.ID == "code_host:local-git" {
			// Keep local-git alongside remote GitLab connections
		}
		out = append(out, st)
	}

	for _, c := range conns {
		state := components.HealthDisabled
		detail := "连接已停用"
		if c.Enabled {
			if c.LastError != "" {
				state = components.HealthDegraded
				detail = c.LastError
			} else {
				state = components.HealthReady
				detail = c.BaseURL
			}
		}
		out = append(out, components.Status{
			ID:        c.Kind + ":" + c.ID,
			Kind:      components.Kind(c.Kind),
			Driver:    c.Driver,
			Name:      c.Name,
			Enabled:   c.Enabled,
			State:     state,
			Detail:    detail,
			CheckedAt: now,
		})
	}

	for _, kb := range kbs {
		state := components.HealthReady
		detail := fmt.Sprintf("%s · %d 篇文档", kb.SourceType, kb.DocCount)
		if kb.LastError != "" {
			state = components.HealthDegraded
			detail = kb.LastError
		}
		out = append(out, components.Status{
			ID:        "knowledge_base:" + kb.ID,
			Kind:      components.KindKnowledgeBase,
			Driver:    kb.SourceType,
			Name:      kb.Name,
			Enabled:   true,
			State:     state,
			Detail:    detail,
			CheckedAt: now,
		})
	}
	return out
}
