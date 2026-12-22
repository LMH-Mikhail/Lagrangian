// Package core 实现 Lagrangian 平台内核用例编排，负责配置加载与热更新、
// SQLite 存储生命周期、组件注册表同步、任务与仓库编排及 API Token 鉴权。
//
// 并发不变量：Service.mu 保护配置、初始化标记与存储句柄，带 Locked 后缀的方法
// 要求调用方已持有 s.mu 写锁；各子系统独立状态锁不得在持有 s.mu 期间执行长耗时 I/O。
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
	// ErrValidation 表示请求参数、业务规则或外部校验未通过（传输层映射为 400）。
	ErrValidation = errors.New("validation error")
	// ErrNotSetup 表示实例尚未完成初始化配置，存储与核心服务不可用。
	ErrNotSetup   = errors.New("instance is not initialized")
)

const (
	apiTokenSecretRef   = "server.api_token"
	tokenCacheTTL       = 2 * time.Second
	orbitIssuesCacheTTL = 15 * time.Second
)

// runnerRuntimeState 聚合自主执行器（AutoRunner）的调度上下文、Cron 去重记录、
// 运行取消句柄、实时引导通道与环境互斥锁协调器。
type runnerRuntimeState struct {
	schedulerCtx     context.Context
	cronExecuted     map[string]time.Time
	runCancels       map[string]context.CancelFunc
	runSteerChans    map[string]chan domain.AutoRunSteer
	runnerDispatchMu sync.Mutex
	envLockCoord     *envLockCoordinator
}

// retentionRuntimeState 维护后台数据清理防重入锁与最近一次清理报告快照。
type retentionRuntimeState struct {
	retentionMu      sync.Mutex
	retentionRunning bool
	lastRetentionMu  sync.RWMutex
	lastRetention    *domain.RetentionCleanupReport
}

// syncRuntimeState 聚合后台自动关联、自动归类、CodeHost 身份缓存与星轨工单缓存状态。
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

// reportJobState 管理异步工作报告生成任务的内存状态与顺序队列。
type reportJobState struct {
	reportJobsMu   sync.RWMutex
	reportJobs     map[string]*reportJobEntry
	reportJobOrder []string
}

// botRuntimeState 维护聊天机器人中心生命周期、LLM 供应商冷却窗口与在途会话取消句柄。
type botRuntimeState struct {
	botHub           *bot.AIBotHub
	llmCooldownMu    sync.RWMutex
	llmCooldownUntil map[string]time.Time
	botInFlightMu    sync.Mutex
	botInFlight      map[string]map[string]context.CancelFunc
}

// Service 是 Lagrangian 内核领域服务聚合根，持有配置、持久化存储、凭据存储、
// 组件注册表以及后台调度/同步/机器人运行时状态，支持多协程安全并发调用。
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
	retentionRuntimeState
	syncRuntimeState
	reportJobState
	botRuntimeState
}

// NewService 基于目录布局与配置文件路径创建内核服务实例。
// 若配置文件已存在，会立即打开 SQLite 存储并预加载 API Token 缓存；
// 若尚未初始化，则返回未就绪实例供 Setup 向导完成首次初始化。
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

// Close 优雅释放服务资源：先关闭外部 LLM CLI 流式进程池，再取消所有在途 AutoRun 并关闭 SQLite 存储。
func (s *Service) Close() error {
	// 先于 s.mu 加锁关闭外部 CLI 进程池，避免子进程退出耗时阻塞核心锁。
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

// SetupStatus 描述实例当前初始化状态、运行环境与生效的默认配置快照。
type SetupStatus struct {
	Initialized   bool          `json:"initialized"`
	ConfigPath    string        `json:"config_path"`
	HostOS        string        `json:"host_os"`
	HostArch      string        `json:"host_arch"`
	SecretBackend string        `json:"secret_backend"`
	DefaultConfig config.Config `json:"default_config"`
}

// SetupStatus 返回实例当前的初始化引导状态与宿主机基础信息。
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

// SetupInitInput 定义首次初始化向导提交的基础服务、存储目录、鉴权与 Git 作者别名配置。
type SetupInitInput struct {
	Mode          string   `json:"mode"`
	Host          string   `json:"host"`
	Port          int      `json:"port"`
	DataDir       string   `json:"data_dir"`
	AuthEnabled   bool     `json:"auth_enabled"`
	APIToken      string   `json:"api_token"`
	AuthorAliases []string `json:"author_aliases"`
}

// SetupInitResult 返回初始化落盘后的完整配置以及自动生成的明文 Token（仅首次生成时非空）。
type SetupInitResult struct {
	Config         config.Config `json:"config"`
	GeneratedToken string        `json:"generated_token,omitempty"`
}

// InitSetup 执行实例初始化：校验并加密持久化 API Token（若启用鉴权）、写入 config.yaml、
// 打开 SQLite 存储并同步组件注册表。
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

// IsInitialized 返回实例是否已完成初始化。
func (s *Service) IsInitialized() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.initialized
}

// Config 返回当前生效配置的只读值拷贝。
func (s *Service) Config() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// UpdateConfig 全量保存并热生效新配置，若存储路径变更则自动重连 SQLite。
func (s *Service) UpdateConfig(next config.Config) (config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveConfigLocked(next)
}

// SystemConfigPatch 用于局部更新平台级基础设置，未提供的指针字段保持原值不变。
type SystemConfigPatch struct {
	Server               *config.ServerConfig               `json:"server,omitempty"`
	Storage              *config.StorageConfig              `json:"storage,omitempty"`
	Workflow             *config.WorkflowConfig             `json:"workflow,omitempty"`
	Orbit                *config.OrbitConfig                `json:"orbit,omitempty"`
	ProgressDigest       *config.ProgressDigestConfig       `json:"progress_digest,omitempty"`
	AutoTriage           *config.AutoTriageConfig           `json:"auto_triage,omitempty"`
	WorkflowTemplateSync *config.WorkflowTemplateSyncConfig `json:"workflow_template_sync,omitempty"`
	Retention            *config.RetentionConfig            `json:"retention,omitempty"`
}

// UpdateSystemConfig 仅局部更新系统级配置（Server/Storage/Workflow/Orbit 等），
// 不影响已配置的外部组件插槽与凭据引用。
func (s *Service) UpdateSystemConfig(patch SystemConfigPatch) (config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.cfg
	if patch.Server != nil {
		srv := *patch.Server
		// 强制保留凭据存储管理的 APITokenRef，防止普通配置表单覆盖或清空令牌引用。
		srv.APITokenRef = s.cfg.Server.APITokenRef
		// 切换运行模式时清空显式 Host，使 EffectiveHost() 按模式重新推导默认监听地址（standalone=127.0.0.1, server=0.0.0.0）。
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
	if patch.Retention != nil {
		next.Retention = *patch.Retention
	}
	return s.saveConfigLocked(next)
}

// ComponentConfigInput 封装单个组件族的配置更新入参。
type ComponentConfigInput struct {
	Git    *config.GitConfig      `json:"git,omitempty"`
	Slots  []config.ComponentSlot `json:"slots,omitempty"`
	MCP    *config.MCPConfig      `json:"mcp,omitempty"`
	Runner *config.RunnerConfig   `json:"runner,omitempty"`
}

// UpdateComponentConfig 按组件族独立更新配置并触发注册表同步。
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
			// 保留隐藏内部开关 EnableAutoPickup，防止前端配置保存接口意外开启或覆写该门控。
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

// ValidateAPIToken 校验访问令牌强度：至少 10 个字符、不含空白，且同时包含大写、小写、数字与特殊符号。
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

// GetAPIToken 从平台加密凭据库读取当前生效的 API Token 及鉴权开关状态。
// 实例未初始化时返回 ErrNotSetup。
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

// SetAPIToken 更新平台凭据库中的 API Token（支持自动生成高强度令牌或写入经强度校验的自定义令牌），
// 同时确保 config.yaml 开启 auth_enabled 并记录 api_token_ref。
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

// VerifyToken 使用常量时间比对校验客户端提交的 Bearer Token。
// 未初始化或未启用鉴权时直接放行；缓存过期或比对失败时会自动回源凭据库刷新，
// 以保证 CLI 修改令牌后无需重启运行中的服务端即可热生效。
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

	// 缓存过期或令牌失配时升级为写锁回源凭据库，兼容外部进程（如 CLI `token set`）热更新令牌。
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

// ComponentStatuses 返回聚合了配置注册表、数据库集成连接与实时运行态的组件健康快照。
func (s *Service) ComponentStatuses(ctx context.Context) []components.Status {
	return s.liveComponentStatuses(ctx)
}

// ListWorkstations 返回已注册的所有工作站节点列表。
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
	// 先保证 4 类必填字符各至少出现 1 次，再补充 24 位随机混合字符并通过 Fisher-Yates 洗牌打散位置。
	buf := make([]byte, 28)
	buf[0] = pick(uppers)
	buf[1] = pick(lowers)
	buf[2] = pick(digits)
	buf[3] = pick(specials)
	for i := 4; i < len(buf); i++ {
		buf[i] = pick(all)
	}
	// 使用 crypto/rand 执行 Fisher-Yates 洗牌，消除固定前 4 位字符类别特征。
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
