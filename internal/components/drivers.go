package components

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// DriverConfig carries normalized, decrypted runtime parameters to construct an
// L2 CodeHost or IssueTracker client without leaking L1 domain/storage types.
type DriverConfig struct {
	ID       string
	Name     string
	BaseURL  string
	AuthType string
	Username string
	Secret   string
	Options  map[string]string
}

// OAuthSessionPayload is the driver-neutral serialized OAuth2 session stored in
// secret storage for code hosts that support password-grant OAuth token refresh.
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
