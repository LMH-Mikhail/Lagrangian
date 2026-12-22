// 文件职责：提供 L2 外部适配器驱动的全局静态注册表与工厂契约（CodeHost / IssueTracker /
// AgentOrchestrator / WikiProvider），使 L1 内核可按驱动名动态校验认证方式、归一化 BaseURL
// 并实例化客户端，而无需在内核中硬编码各厂商分支。
package components

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// DriverConfig 承载经 L1 解密与归一化后的运行时连接参数，用于构造 L2 客户端。
// 该结构刻意独立于 L1 domain/storage 模型，防止 L2 适配器反向依赖存储层细节；
// Secret 仅在内存中传递，严禁被驱动写入日志或磁盘。
type DriverConfig struct {
	ID       string
	Name     string
	BaseURL  string
	AuthType string
	Username string
	Secret   string
	Options  map[string]string
}

// OAuthSessionPayload 是驱动中性的 OAuth2 会话序列化载荷，
// 供支持密码授权与 refresh_token 刷新的 CodeHost 适配器加密落入平台 secret 存储。
type OAuthSessionPayload struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresAt    int64  `json:"expires_at"`
}

func ParseOAuthSessionPayload(raw string) (OAuthSessionPayload, error) {
	var p OAuthSessionPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return OAuthSessionPayload{}, err
	}
	return p, nil
}

func (p OAuthSessionPayload) MarshalString() (string, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// CodeHostDriverSpec 描述一个可注册的 CodeHost 驱动元信息与构造函数。
// 各具体驱动（如 gitlab、github）在 init() 中调用 RegisterCodeHostDriver 完成自注册，
// 上层按驱动名查找即可获取支持的认证方式、Git HTTP Token 用户名（如 oauth2 / x-access-token）
// 以及可选的 OAuth 换取/刷新钩子。
type CodeHostDriverSpec struct {
	Driver                string
	SupportedAuthTypes    []string
	DefaultAuthType       string
	GitHTTPUsername       string // e.g. "oauth2" or "x-access-token" when cloning over HTTP with a token
	NormalizeBaseURL      func(raw string) string
	ProjectWebURL         func(baseURL, fullPath string) string
	NewClient             func(cfg DriverConfig) CodeHost
	ExchangePasswordToken func(ctx context.Context, baseURL, username, password string) (OAuthSessionPayload, error)
	RefreshOAuthToken     func(ctx context.Context, baseURL, refreshToken string) (OAuthSessionPayload, error)
}

func (s CodeHostDriverSpec) SupportsAuthType(authType string) bool {
	target := strings.ToLower(strings.TrimSpace(authType))
	for _, a := range s.SupportedAuthTypes {
		if strings.EqualFold(a, target) {
			return true
		}
	}
	return false
}

// IssueTrackerDriverSpec 描述外部工单系统驱动的注册元信息与客户端工厂。
type IssueTrackerDriverSpec struct {
	Driver             string
	SupportedAuthTypes []string
	DefaultAuthType    string
	NormalizeBaseURL   func(raw string) string
	NewClient          func(cfg DriverConfig) IssueTracker
}

func (s IssueTrackerDriverSpec) SupportsAuthType(authType string) bool {
	target := strings.ToLower(strings.TrimSpace(authType))
	for _, a := range s.SupportedAuthTypes {
		if strings.EqualFold(a, target) {
			return true
		}
	}
	return false
}

// OrchestratorDriverSpec 描述外部 Agent 编排平台驱动的注册元信息与客户端工厂。
type OrchestratorDriverSpec struct {
	Driver             string
	SupportedAuthTypes []string
	DefaultAuthType    string
	NormalizeBaseURL   func(raw string) string
	NewClient          func(cfg DriverConfig) AgentOrchestrator
}

func (s OrchestratorDriverSpec) SupportsAuthType(authType string) bool {
	target := strings.ToLower(strings.TrimSpace(authType))
	for _, a := range s.SupportedAuthTypes {
		if strings.EqualFold(a, target) {
			return true
		}
	}
	return false
}

// WikiDriverSpec 描述外部 Wiki 平台驱动的注册元信息与客户端工厂。
type WikiDriverSpec struct {
	Driver             string
	SupportedAuthTypes []string
	DefaultAuthType    string
	NormalizeBaseURL   func(raw string) string
	NewClient          func(cfg DriverConfig) WikiProvider
}

func (s WikiDriverSpec) SupportsAuthType(authType string) bool {
	target := strings.ToLower(strings.TrimSpace(authType))
	for _, a := range s.SupportedAuthTypes {
		if strings.EqualFold(a, target) {
			return true
		}
	}
	return false
}

// 全局驱动注册表，使用读写锁保护：启动阶段由各驱动包 init() 写入，运行期主要为并发只读查询。
var (
	driversMu           sync.RWMutex
	codeHostDrivers     = map[string]CodeHostDriverSpec{}
	issueTrackerDrivers = map[string]IssueTrackerDriverSpec{}
	orchestratorDrivers = map[string]OrchestratorDriverSpec{}
	wikiDrivers         = map[string]WikiDriverSpec{}
)

func RegisterCodeHostDriver(spec CodeHostDriverSpec) {
	key := strings.ToLower(strings.TrimSpace(spec.Driver))
	if key == "" {
		return
	}
	spec.Driver = key
	driversMu.Lock()
	codeHostDrivers[key] = spec
	driversMu.Unlock()
}

func RegisterIssueTrackerDriver(spec IssueTrackerDriverSpec) {
	key := strings.ToLower(strings.TrimSpace(spec.Driver))
	if key == "" {
		return
	}
	spec.Driver = key
	driversMu.Lock()
	issueTrackerDrivers[key] = spec
	driversMu.Unlock()
}

func RegisterOrchestratorDriver(spec OrchestratorDriverSpec) {
	key := strings.ToLower(strings.TrimSpace(spec.Driver))
	if key == "" {
		return
	}
	spec.Driver = key
	driversMu.Lock()
	orchestratorDrivers[key] = spec
	driversMu.Unlock()
}

func GetCodeHostDriver(driver string) (CodeHostDriverSpec, bool) {
	driversMu.RLock()
	defer driversMu.RUnlock()
	spec, ok := codeHostDrivers[strings.ToLower(strings.TrimSpace(driver))]
	return spec, ok
}

func GetIssueTrackerDriver(driver string) (IssueTrackerDriverSpec, bool) {
	driversMu.RLock()
	defer driversMu.RUnlock()
	spec, ok := issueTrackerDrivers[strings.ToLower(strings.TrimSpace(driver))]
	return spec, ok
}

func GetOrchestratorDriver(driver string) (OrchestratorDriverSpec, bool) {
	driversMu.RLock()
	defer driversMu.RUnlock()
	spec, ok := orchestratorDrivers[strings.ToLower(strings.TrimSpace(driver))]
	return spec, ok
}

func SupportedCodeHostDrivers() []string {
	driversMu.RLock()
	defer driversMu.RUnlock()
	out := make([]string, 0, len(codeHostDrivers))
	for k := range codeHostDrivers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func SupportedIssueTrackerDrivers() []string {
	driversMu.RLock()
	defer driversMu.RUnlock()
	out := make([]string, 0, len(issueTrackerDrivers))
	for k := range issueTrackerDrivers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func SupportedOrchestratorDrivers() []string {
	driversMu.RLock()
	defer driversMu.RUnlock()
	out := make([]string, 0, len(orchestratorDrivers))
	for k := range orchestratorDrivers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func RegisterWikiDriver(spec WikiDriverSpec) {
	key := strings.ToLower(strings.TrimSpace(spec.Driver))
	if key == "" {
		return
	}
	spec.Driver = key
	driversMu.Lock()
	wikiDrivers[key] = spec
	driversMu.Unlock()
}

func GetWikiDriver(driver string) (WikiDriverSpec, bool) {
	driversMu.RLock()
	defer driversMu.RUnlock()
	spec, ok := wikiDrivers[strings.ToLower(strings.TrimSpace(driver))]
	return spec, ok
}

func SupportedWikiDrivers() []string {
	driversMu.RLock()
	defer driversMu.RUnlock()
	out := make([]string, 0, len(wikiDrivers))
	for k := range wikiDrivers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ValidateDriverAuth 在保存或测试连接配置前执行统一门禁校验：
// 确认连接类型、驱动标识已注册且所选 authType 属于该驱动声明的白名单。
func ValidateDriverAuth(kind, driver, authType string) error {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "code_host":
		spec, ok := GetCodeHostDriver(driver)
		if !ok {
			return fmt.Errorf("不支持的代码托管驱动 %q（支持：%s）", driver, strings.Join(SupportedCodeHostDrivers(), "/"))
		}
		if !spec.SupportsAuthType(authType) {
			return fmt.Errorf("驱动 %s 仅支持认证方式：%s", spec.Driver, strings.Join(spec.SupportedAuthTypes, " / "))
		}
		return nil
	case "issue_tracker":
		spec, ok := GetIssueTrackerDriver(driver)
		if !ok {
			return fmt.Errorf("不支持的外部工单驱动 %q（支持：%s）", driver, strings.Join(SupportedIssueTrackerDrivers(), "/"))
		}
		if !spec.SupportsAuthType(authType) {
			return fmt.Errorf("驱动 %s 仅支持认证方式：%s", spec.Driver, strings.Join(spec.SupportedAuthTypes, " / "))
		}
		return nil
	case "agent_orchestrator":
		spec, ok := GetOrchestratorDriver(driver)
		if !ok {
			return fmt.Errorf("不支持的外部编排平台驱动 %q（支持：%s）", driver, strings.Join(SupportedOrchestratorDrivers(), "/"))
		}
		if !spec.SupportsAuthType(authType) {
			return fmt.Errorf("驱动 %s 仅支持认证方式：%s", spec.Driver, strings.Join(spec.SupportedAuthTypes, " / "))
		}
		return nil
	case "wiki_provider":
		spec, ok := GetWikiDriver(driver)
		if !ok {
			return fmt.Errorf("不支持的 Wiki 驱动 %q（支持：%s）", driver, strings.Join(SupportedWikiDrivers(), "/"))
		}
		if !spec.SupportsAuthType(authType) {
			return fmt.Errorf("驱动 %s 仅支持认证方式：%s", spec.Driver, strings.Join(spec.SupportedAuthTypes, " / "))
		}
		return nil
	default:
		return fmt.Errorf("不支持的连接类型 %q", kind)
	}
}
