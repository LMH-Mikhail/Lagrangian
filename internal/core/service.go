// Package core implements Lagrangian's domain use cases and orchestrates
// configuration, persistence, Git reconciliation, and component registries.
package core

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/bot"
	"github.com/lagrangian-dev/lagrangian/internal/components/llm"
	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/platform/paths"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
	"github.com/lagrangian-dev/lagrangian/internal/platform/textutil"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

var (
	ErrValidation = errors.New("validation error")
	ErrNotSetup   = errors.New("instance is not initialized")
)

const (
	apiTokenSecretRef   = "server.api_token"
	tokenCacheTTL       = 2 * time.Second
	orbitIssuesCacheTTL = 15 * time.Second
)

// runnerRuntimeState groups autonomous runner cancellation, steering, cron, and env-lock coordination state.
type runnerRuntimeState struct {
	schedulerCtx     context.Context
	cronExecuted     map[string]bool
	runCancels       map[string]context.CancelFunc
	runSteerChans    map[string]chan domain.AutoRunSteer
	runnerDispatchMu sync.Mutex
	envLockCoord     *envLockCoordinator
}

// syncRuntimeState groups background auto-link, auto-triage, codehost identity, and orbit caches.
type syncRuntimeState struct {
	autoLinkMu        sync.Mutex
	autoLinkRunning   bool
	autoLinkCacheMu   sync.RWMutex
	autoLinkSettledAt map[string]time.Time
	autoTriageMu      sync.Mutex
	autoTriageRunning bool
	codeHostUserCache map[string]cachedCodeHostUser
	orbitIssuesCache  []orbitTrackedIssue
	orbitIssuesAt     time.Time
}

// reportJobState groups asynchronous report generation job tracking.
type reportJobState struct {
	reportJobsMu   sync.RWMutex
	reportJobs     map[string]*reportJobEntry
	reportJobOrder []string
}

// botRuntimeState groups bot hub lifecycle, LLM provider cooldowns, and in-flight turn cancellation.
type botRuntimeState struct {
	botHub           *bot.AIBotHub
	llmCooldownMu    sync.RWMutex
	llmCooldownUntil map[string]time.Time
	botInFlightMu    sync.Mutex
	botInFlight      map[string]map[string]context.CancelFunc
}

type Service struct {
	mu            sync.RWMutex
	layout        paths.Layout
	configPath    string
	cfg           config.Config
	initialized   bool
	store         *storage.Store
	secretStore   secrets.Store
	registry      *components.Registry
	cachedToken   string
	tokenLoadedAt time.Time

	runnerRuntimeState
	syncRuntimeState
	reportJobState
	botRuntimeState
}

func NewService(layout paths.Layout, configPath string, secretStore secrets.Store) (*Service, error) {
	cfg, exists, err := config.Load(configPath, layout)
	if err != nil {
		return nil, err
	}

	reg := components.NewRegistry()
	reg.SyncFromConfig(cfg)

	svc := &Service{
		layout:      layout,
		configPath:  configPath,
		cfg:         cfg,
		initialized: exists,
		secretStore: secretStore,
		registry:    reg,
	}

	if exists {
		if err := svc.openStorageLocked(); err != nil {
			return nil, err
		}
		svc.loadAPITokenLocked()
	}
	return svc, nil
}

func (s *Service) Close() error {
	llm.CloseCLIStreamPools()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, fn := range s.runCancels {
		if fn != nil {
			fn()
		}
		delete(s.runCancels, id)
	}
	if s.store != nil {
		return s.store.Close()
	}
	return nil
}

func (s *Service) openStorageLocked() error {
	if s.store != nil {
		_ = s.store.Close()
		s.store = nil
	}
	st, err := storage.Open(s.cfg.Storage.DBPath, s.cfg.Storage.AttachmentsDir)
	if err != nil {
		return err
	}
	s.store = st
	return nil
}

func (s *Service) loadAPITokenLocked() {
	s.cachedToken = ""
	s.tokenLoadedAt = time.Now()
	if !s.cfg.Server.AuthEnabled || s.cfg.Server.APITokenRef == "" || s.secretStore == nil {
		return
	}
	if tok, err := s.secretStore.Get(s.cfg.Server.APITokenRef); err == nil {
		s.cachedToken = tok
	}
}

// --- Setup & Config ---

type SetupStatus struct {
	Initialized   bool          `json:"initialized"`
	ConfigPath    string        `json:"config_path"`
	HostOS        string        `json:"host_os"`
	HostArch      string        `json:"host_arch"`
	SecretBackend string        `json:"secret_backend"`
	DefaultConfig config.Config `json:"default_config"`
}

func (s *Service) SetupStatus() SetupStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	backend := "none"
	if s.secretStore != nil {
		backend = s.secretStore.BackendName()
	}
	return SetupStatus{
		Initialized:   s.initialized,
		ConfigPath:    s.configPath,
		HostOS:        runtime.GOOS,
		HostArch:      runtime.GOARCH,
		SecretBackend: backend,
		DefaultConfig: s.cfg,
	}
}

type SetupInitInput struct {
	Mode          string   `json:"mode"`
	Host          string   `json:"host"`
	Port          int      `json:"port"`
	DataDir       string   `json:"data_dir"`
	AuthEnabled   bool     `json:"auth_enabled"`
	APIToken      string   `json:"api_token"`
	AuthorAliases []string `json:"author_aliases"`
}

type SetupInitResult struct {
	Config         config.Config `json:"config"`
	GeneratedToken string        `json:"generated_token,omitempty"`
}

func (s *Service) InitSetup(input SetupInitInput) (SetupInitResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg := config.Default(s.layout)
	if input.Mode != "" {
		cfg.Server.Mode = input.Mode
	}
	if strings.TrimSpace(input.Host) != "" {
		cfg.Server.Host = strings.TrimSpace(input.Host)
	}
	if input.Port > 0 {
		cfg.Server.Port = input.Port
	}
	if strings.TrimSpace(input.DataDir) != "" {
		cfg.Storage.DataDir = strings.TrimSpace(input.DataDir)
		cfg.Storage.DBPath = filepath.Join(cfg.Storage.DataDir, "lagrangian.sqlite")
		cfg.Storage.AttachmentsDir = filepath.Join(cfg.Storage.DataDir, "attachments")
	}
	cfg.Server.AuthEnabled = input.AuthEnabled
	cfg.Git.AuthorAliases = cleanStrings(input.AuthorAliases)

	var generatedToken string
	if cfg.Server.AuthEnabled {
		tok := strings.TrimSpace(input.APIToken)
		if tok == "" {
			tok = randomToken()
			generatedToken = tok
		} else if err := ValidateAPIToken(tok); err != nil {
			return SetupInitResult{}, err
		}
		if s.secretStore == nil {
			return SetupInitResult{}, errors.New("secret store is not available")
		}
		if err := s.secretStore.Set(apiTokenSecretRef, tok); err != nil {
			return SetupInitResult{}, fmt.Errorf("persist api token: %w", err)
		}
		cfg.Server.APITokenRef = apiTokenSecretRef
		s.cachedToken = tok
		s.tokenLoadedAt = time.Now()
	} else {
		cfg.Server.APITokenRef = ""
		s.cachedToken = ""
		s.tokenLoadedAt = time.Now()
	}

	if err := config.Save(s.configPath, cfg, s.layout); err != nil {
		return SetupInitResult{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	s.cfg = cfg
	s.initialized = true
	if err := s.openStorageLocked(); err != nil {
		return SetupInitResult{}, err
	}
	s.registry.SyncFromConfig(cfg)

	return SetupInitResult{Config: cfg, GeneratedToken: generatedToken}, nil
}

func (s *Service) IsInitialized() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.initialized
}

func (s *Service) Config() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func (s *Service) UpdateConfig(next config.Config) (config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveConfigLocked(next)
}

type SystemConfigPatch struct {
	Server               *config.ServerConfig               `json:"server,omitempty"`
	Storage              *config.StorageConfig              `json:"storage,omitempty"`
	Workflow             *config.WorkflowConfig             `json:"workflow,omitempty"`
	Orbit                *config.OrbitConfig                `json:"orbit,omitempty"`
	ProgressDigest       *config.ProgressDigestConfig       `json:"progress_digest,omitempty"`
	AutoTriage           *config.AutoTriageConfig           `json:"auto_triage,omitempty"`
	WorkflowTemplateSync *config.WorkflowTemplateSyncConfig `json:"workflow_template_sync,omitempty"`
}

// UpdateSystemConfig updates only base system settings (server/storage/workflow/orbit)
// without touching any pluggable component configurations.
func (s *Service) UpdateSystemConfig(patch SystemConfigPatch) (config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.cfg
	if patch.Server != nil {
		srv := *patch.Server
		// Preserve secret reference managed by credential store.
		srv.APITokenRef = s.cfg.Server.APITokenRef
		// Clear host so EffectiveHost() derives cleanly from mode (standalone=127.0.0.1, server=0.0.0.0).
		if srv.Mode != s.cfg.Server.Mode {
			srv.Host = ""
		}
		next.Server = srv
	}
	if patch.Storage != nil {
		st := *patch.Storage
		if st.DataDir != "" && st.DataDir != s.cfg.Storage.DataDir {
			st.DBPath = filepath.Join(st.DataDir, "lagrangian.sqlite")
			st.AttachmentsDir = filepath.Join(st.DataDir, "attachments")
		}
		next.Storage = st
	}
	if patch.Workflow != nil {
		next.Workflow = *patch.Workflow
	}
	if patch.Orbit != nil {
		next.Orbit = *patch.Orbit
	}
	if patch.ProgressDigest != nil {
		next.ProgressDigest = *patch.ProgressDigest
	}
	if patch.AutoTriage != nil {
		next.AutoTriage = *patch.AutoTriage
	}
	if patch.WorkflowTemplateSync != nil {
		next.WorkflowTemplateSync = *patch.WorkflowTemplateSync
	}
	return s.saveConfigLocked(next)
}

type ComponentConfigInput struct {
	Git    *config.GitConfig      `json:"git,omitempty"`
	Slots  []config.ComponentSlot `json:"slots,omitempty"`
	MCP    *config.MCPConfig      `json:"mcp,omitempty"`
	Runner *config.RunnerConfig   `json:"runner,omitempty"`
}

// UpdateComponentConfig updates a single component family independently.
func (s *Service) UpdateComponentConfig(kind components.Kind, in ComponentConfigInput) (config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.cfg
	switch kind {
	case components.KindCodeHost:
		if in.Git != nil {
			next.Git = config.GitConfig{
				AuthorAliases:       cleanStrings(in.Git.AuthorAliases),
				AutoReconcileRebase: in.Git.AutoReconcileRebase,
				BaseBranchPatterns:  cleanStrings(in.Git.BaseBranchPatterns),
			}
		}
		if in.Slots != nil {
			next.Components.CodeHosts = in.Slots
		}
	case components.KindIssueTracker:
		if in.Slots != nil {
			next.Components.IssueTrackers = in.Slots
		}
	case components.KindKnowledgeBase:
		if in.Slots != nil {
			next.Components.KnowledgeBases = in.Slots
		}
	case components.KindAgentSource:
		if in.Slots != nil {
			next.Components.AgentSources = in.Slots
		}
	case components.KindLLMProvider:
		if in.Slots != nil {
			next.Components.LLMProviders = in.Slots
		}
	case components.KindBotChannel:
		if in.Slots != nil {
			next.Components.Bots = in.Slots
		}
	case components.KindMCPGateway:
		if in.MCP != nil {
			next.Components.MCP = *in.MCP
		}
	case components.KindAutoRunner:
		if in.Runner != nil {
			r := *in.Runner
			// Preserve hidden internal EnableAutoPickup flag so UI config saves cannot toggle it.
			r.EnableAutoPickup = s.cfg.Components.Runner.EnableAutoPickup
			next.Components.Runner = r
		}
	default:
		return config.Config{}, fmt.Errorf("%w: 未知组件类型 %q", ErrValidation, kind)
	}
	return s.saveConfigLocked(next)
}

func (s *Service) saveConfigLocked(next config.Config) (config.Config, error) {
	prevDB := s.cfg.Storage.DBPath
	prevAtt := s.cfg.Storage.AttachmentsDir
	next.Normalize(s.layout)
	if err := config.Save(s.configPath, next, s.layout); err != nil {
		return config.Config{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	s.cfg = next
	s.initialized = true
	if s.store == nil || prevDB != next.Storage.DBPath || prevAtt != next.Storage.AttachmentsDir {
		if err := s.openStorageLocked(); err != nil {
			return config.Config{}, err
		}
	}
	s.loadAPITokenLocked()
	s.registry.SyncFromConfig(next)
	return s.cfg, nil
}

// ValidateAPIToken enforces the token strength policy: at least 10 characters,
// no whitespace, and containing uppercase, lowercase, digit, and special symbol.
func ValidateAPIToken(token string) error {
	if token == "" {
		return fmt.Errorf("%w: 访问令牌不能为空", ErrValidation)
	}
	var hasUpper, hasLower, hasDigit, hasSpecial bool
	runeCount := 0
	for _, r := range token {
		runeCount++
		if unicode.IsSpace(r) {
			return fmt.Errorf("%w: 访问令牌不能包含空白字符", ErrValidation)
		}
		switch {
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsDigit(r):
			hasDigit = true
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			hasSpecial = true
		}
	}
	var missing []string
	if runeCount < 10 {
		missing = append(missing, "至少 10 位长度")
	}
	if !hasUpper {
		missing = append(missing, "大写字母")
	}
	if !hasLower {
		missing = append(missing, "小写字母")
	}
	if !hasDigit {
		missing = append(missing, "数字")
	}
	if !hasSpecial {
		missing = append(missing, "特殊符号")
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: 访问令牌不符合强度要求（缺少：%s）", ErrValidation, strings.Join(missing, "、"))
	}
	return nil
}

// GetAPIToken reads the current active API token from the platform secret store.
func (s *Service) GetAPIToken() (token string, authEnabled bool, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.initialized {
		return "", false, ErrNotSetup
	}
	if !s.cfg.Server.AuthEnabled {
		return "", false, nil
	}
	if s.secretStore == nil {
		return "", true, errors.New("secret store is not available")
	}
	ref := s.cfg.Server.APITokenRef
	if ref == "" {
		ref = apiTokenSecretRef
	}
	tok, err := s.secretStore.Get(ref)
	if err != nil {
		return "", true, err
	}
	return tok, true, nil
}

// SetAPIToken updates the API token in the platform secret store (either a
// validated custom token or a newly generated strong token) and ensures
// auth_enabled and api_token_ref are persisted in config.yaml.
func (s *Service) SetAPIToken(newToken string, generate bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.initialized {
		return "", ErrNotSetup
	}
	if s.secretStore == nil {
		return "", errors.New("secret store is not available")
	}

	tok := newToken
	if generate {
		tok = randomToken()
	} else {
		if err := ValidateAPIToken(tok); err != nil {
			return "", err
		}
	}

	ref := s.cfg.Server.APITokenRef
	if ref == "" {
		ref = apiTokenSecretRef
	}
	if err := s.secretStore.Set(ref, tok); err != nil {
		return "", fmt.Errorf("persist api token: %w", err)
	}

	if !s.cfg.Server.AuthEnabled || s.cfg.Server.APITokenRef != ref {
		next := s.cfg
		next.Server.AuthEnabled = true
		next.Server.APITokenRef = ref
		if err := config.Save(s.configPath, next, s.layout); err != nil {
			return "", fmt.Errorf("save config: %w", err)
		}
		s.cfg = next
	}
	s.cachedToken = tok
	s.tokenLoadedAt = time.Now()
	return tok, nil
}

func (s *Service) VerifyToken(candidate string) bool {
	s.mu.RLock()
	if !s.initialized || !s.cfg.Server.AuthEnabled {
		s.mu.RUnlock()
		return true
	}
	cached := s.cachedToken
	fresh := time.Since(s.tokenLoadedAt) <= tokenCacheTTL
	s.mu.RUnlock()

	if fresh && cached != "" && subtle.ConstantTimeCompare([]byte(candidate), []byte(cached)) == 1 {
		return true
	}

	// Reload from secret store when cache TTL expired or token mismatched so
	// CLI `token set` updates take effect without restarting the running server.
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.initialized || !s.cfg.Server.AuthEnabled {
		return true
	}
	s.loadAPITokenLocked()
	if s.cachedToken == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.cachedToken)) == 1
}

func (s *Service) ComponentStatuses(ctx context.Context) []components.Status {
	return s.liveComponentStatuses(ctx)
}

func (s *Service) ListWorkstations(ctx context.Context) ([]domain.WorkstationNode, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListWorkstations(ctx)
}

func (s *Service) requireStore() (*storage.Store, config.Config, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.initialized || s.store == nil {
		return nil, s.cfg, ErrNotSetup
	}
	return s.store, s.cfg, nil
}

// --- Helpers ---

func normalizePriority(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "low", "medium", "high", "urgent":
		return strings.ToLower(strings.TrimSpace(p))
	default:
		return "medium"
	}
}

func cleanStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, v := range in {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func truncateRunes(s string, max int) string {
	return textutil.TruncateRunes(strings.TrimSpace(s), max)
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func randomToken() string {
	const (
		uppers   = "ABCDEFGHJKLMNPQRSTUVWXYZ"
		lowers   = "abcdefghijkmnopqrstuvwxyz"
		digits   = "23456789"
		specials = "!@#$%^&*-_=+"
		all      = uppers + lowers + digits + specials
	)
	pick := func(charset string) byte {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
		if err != nil {
			return charset[0]
		}
		return charset[n.Int64()]
	}
	// Guarantee at least one char from each required class plus 24 mixed chars.
	buf := make([]byte, 28)
	buf[0] = pick(uppers)
	buf[1] = pick(lowers)
	buf[2] = pick(digits)
	buf[3] = pick(specials)
	for i := 4; i < len(buf); i++ {
		buf[i] = pick(all)
	}
	// Fisher-Yates shuffle with crypto/rand
	for i := len(buf) - 1; i > 0; i-- {
		jBig, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			continue
		}
		j := int(jBig.Int64())
		buf[i], buf[j] = buf[j], buf[i]
	}
	return "lg_" + string(buf)
}
