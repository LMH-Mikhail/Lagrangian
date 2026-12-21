// Package core implements Lagrangian's domain use cases and orchestrates
// configuration, persistence, Git reconciliation, and component registries.
package core

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/bot"
	"github.com/lagrangian-dev/lagrangian/internal/components/llm"
	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/platform/paths"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

var (
	ErrValidation = errors.New("validation error")
	ErrNotSetup   = errors.New("instance is not initialized")
)

const (
	apiTokenSecretRef  = "server.api_token"
	tokenCacheTTL      = 2 * time.Second
	orbitIssuesCacheTTL = 15 * time.Second
)

type orbitTrackedIssue struct {
	Key           string
	Title         string
	RemoteState   string
	StateCategory string
	WebURL        string
	ConnectionID  string
}

type Service struct {
	mu               sync.RWMutex
	layout           paths.Layout
	configPath       string
	cfg              config.Config
	initialized      bool
	store            *storage.Store
	secretStore      secrets.Store
	registry         *components.Registry
	cachedToken      string
	tokenLoadedAt    time.Time
	botHub           *bot.AIBotHub
	schedulerCtx     context.Context
	cronExecuted      map[string]bool
	runCancels        map[string]context.CancelFunc
	runSteerChans     map[string]chan domain.AutoRunSteer
	runnerDispatchMu  sync.Mutex
	envLockCoord      *envLockCoordinator
	autoLinkMu        sync.Mutex
	autoLinkRunning   bool
	autoLinkCacheMu   sync.RWMutex
	autoLinkSettledAt map[string]time.Time
	autoTriageMu      sync.Mutex
	autoTriageRunning bool
	codeHostUserCache map[string]cachedCodeHostUser
	orbitIssuesCache  []orbitTrackedIssue
	orbitIssuesAt     time.Time
	reportJobsMu      sync.RWMutex
	reportJobs        map[string]*reportJobEntry
	reportJobOrder    []string
	llmCooldownMu     sync.RWMutex
	llmCooldownUntil  map[string]time.Time
	botInFlightMu     sync.Mutex
	botInFlight       map[string]map[string]context.CancelFunc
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
	Server         *config.ServerConfig         `json:"server,omitempty"`
	Storage        *config.StorageConfig        `json:"storage,omitempty"`
	Workflow       *config.WorkflowConfig       `json:"workflow,omitempty"`
	Orbit          *config.OrbitConfig          `json:"orbit,omitempty"`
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

// --- Tasks ---

type CreateTaskInput struct {
	Title           string                `json:"title"`
	Description     string                `json:"description"`
	Status          string                `json:"status"`
	Priority        string                `json:"priority"`
	NextAction      string                `json:"next_action"`
	Blocker         string                `json:"blocker"`
	ResumeCondition string                `json:"resume_condition"`
	Tags            []string              `json:"tags"`
	DueDate         string                `json:"due_date"`
	ProductLine     string                `json:"product_line,omitempty"`
	AutoScope       *domain.TaskAutoScope `json:"auto_scope,omitempty"`
}

func (s *Service) CreateTask(ctx context.Context, in CreateTaskInput) (domain.Task, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.Task{}, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return domain.Task{}, fmt.Errorf("%w: 任务标题不能为空", ErrValidation)
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = cfg.Workflow.TaskStatuses[0].Key
	}
	if !cfg.HasStatus(status) {
		return domain.Task{}, fmt.Errorf("%w: 未知任务状态 %q", ErrValidation, status)
	}
	priority := normalizePriority(in.Priority)
	now := time.Now().UTC()
	var completedAt *time.Time
	if cfg.StatusCategory(status) == "done" {
		completedAt = &now
	}

	task := domain.Task{
		ID:              uuid.NewString(),
		Title:           title,
		Description:     strings.TrimSpace(in.Description),
		Status:          status,
		Priority:        priority,
		NextAction:      strings.TrimSpace(in.NextAction),
		Blocker:         strings.TrimSpace(in.Blocker),
		ResumeCondition: strings.TrimSpace(in.ResumeCondition),
		Tags:            cleanStrings(in.Tags),
		DueDate:         strings.TrimSpace(in.DueDate),
		ProductLine:     strings.TrimSpace(in.ProductLine),
		AutoScope:       normalizeTaskAutoScope(in.AutoScope),
		Archived:        false,
		CreatedAt:       now,
		UpdatedAt:       now,
		CompletedAt:     completedAt,
	}
	return store.CreateTask(ctx, task)
}

type UpdateTaskInput struct {
	Title           *string               `json:"title"`
	Description     *string               `json:"description"`
	Status          *string               `json:"status"`
	Priority        *string               `json:"priority"`
	NextAction      *string               `json:"next_action"`
	Blocker         *string               `json:"blocker"`
	ResumeCondition *string               `json:"resume_condition"`
	Tags            *[]string             `json:"tags"`
	DueDate         *string               `json:"due_date"`
	ProductLine     *string               `json:"product_line"`
	AutoScope       *domain.TaskAutoScope `json:"auto_scope,omitempty"`
	Archived        *bool                 `json:"archived"`
}

func (s *Service) UpdateTask(ctx context.Context, id string, in UpdateTaskInput) (domain.Task, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.Task{}, err
	}
	task, err := store.GetTask(ctx, id)
	if err != nil {
		return domain.Task{}, err
	}
	prevStatus := task.Status
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" {
			return domain.Task{}, fmt.Errorf("%w: 任务标题不能为空", ErrValidation)
		}
		task.Title = t
	}
	if in.Description != nil {
		task.Description = strings.TrimSpace(*in.Description)
	}
	if in.Status != nil {
		st := strings.TrimSpace(*in.Status)
		if !cfg.HasStatus(st) {
			return domain.Task{}, fmt.Errorf("%w: 未知任务状态 %q", ErrValidation, st)
		}
		now := time.Now().UTC()
		if st != task.Status {
			task.StatusLockedAt = now.Format(time.RFC3339Nano)
		}
		task.Status = st
		if cfg.StatusCategory(st) == "done" {
			if task.CompletedAt == nil {
				task.CompletedAt = &now
			}
		} else {
			task.CompletedAt = nil
		}
	}
	if in.Priority != nil {
		task.Priority = normalizePriority(*in.Priority)
	}
	if in.NextAction != nil {
		task.NextAction = strings.TrimSpace(*in.NextAction)
	}
	if in.Blocker != nil {
		task.Blocker = strings.TrimSpace(*in.Blocker)
	}
	if in.ResumeCondition != nil {
		task.ResumeCondition = strings.TrimSpace(*in.ResumeCondition)
	}
	if in.Tags != nil {
		task.Tags = cleanStrings(*in.Tags)
	}
	if in.DueDate != nil {
		task.DueDate = strings.TrimSpace(*in.DueDate)
	}
	if in.ProductLine != nil {
		task.ProductLine = strings.TrimSpace(*in.ProductLine)
	}
	if in.AutoScope != nil {
		task.AutoScope = normalizeTaskAutoScope(in.AutoScope)
	}
	if in.Archived != nil {
		task.Archived = *in.Archived
	}
	task.UpdatedAt = time.Now().UTC()
	updated, err := store.UpdateTask(ctx, task)
	if err != nil {
		return domain.Task{}, err
	}
	if in.Status != nil && updated.Status != prevStatus && !updated.Archived &&
		cfg.ProgressDigest.Enabled && cfg.ProgressDigest.OnStatusChange {
		s.triggerProgressDigestAsync(updated.ID, "status_change")
	}
	return updated, nil
}

func (s *Service) DeleteTask(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteTask(ctx, id)
}

func (s *Service) ListTasks(ctx context.Context, f storage.TaskFilter) ([]domain.Task, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListTasks(ctx, f)
}

func (s *Service) GetTaskDetail(ctx context.Context, id string) (domain.TaskDetail, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.TaskDetail{}, err
	}
	task, err := store.GetTask(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	subtasks, err := store.ListTaskSubtasks(ctx, id, false)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	progress, err := store.ListProgress(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	attachments, err := store.ListAttachments(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	byProgress := map[string][]domain.Attachment{}
	for _, a := range attachments {
		if a.ProgressID != "" {
			byProgress[a.ProgressID] = append(byProgress[a.ProgressID], a)
		}
	}
	for i := range progress {
		progress[i].Attachments = byProgress[progress[i].ID]
	}

	repos, err := store.ListRepoBindings(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	commits, err := store.ListCommitLinks(ctx, id, false)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	remoteLinks, err := store.ListRemoteLinks(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}
	agentThreads, err := store.ListTaskAgentThreads(ctx, id)
	if err != nil {
		return domain.TaskDetail{}, err
	}

	return domain.TaskDetail{
		Task:         task,
		Subtasks:     subtasks,
		Progress:     progress,
		Attachments:  attachments,
		Repos:        repos,
		Commits:      commits,
		RemoteLinks:  remoteLinks,
		AgentThreads: agentThreads,
	}, nil
}

// --- Progress & Attachments ---

type AddProgressInput struct {
	Title      string `json:"title"`
	Body       string `json:"body"`
	OccurredOn string `json:"occurred_on"`
	Source     string `json:"source"`
	DedupKey   string `json:"dedup_key,omitempty"`
}

func (s *Service) AddProgress(ctx context.Context, taskID string, in AddProgressInput) (domain.ProgressEntry, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ProgressEntry{}, err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return domain.ProgressEntry{}, err
	}
	body := strings.TrimSpace(in.Body)
	title := strings.TrimSpace(in.Title)
	if title == "" {
		if body == "" {
			return domain.ProgressEntry{}, fmt.Errorf("%w: 进展标题或正文不能同时为空", ErrValidation)
		}
		firstLine := strings.SplitN(body, "\n", 2)[0]
		title = truncateRunes(firstLine, 60)
	}
	occurredOn := strings.TrimSpace(in.OccurredOn)
	if occurredOn == "" {
		occurredOn = time.Now().Format("2006-01-02")
	}
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "manual"
	}
	dedupKey := strings.TrimSpace(in.DedupKey)
	now := time.Now().UTC()
	entry := domain.ProgressEntry{
		ID:         uuid.NewString(),
		TaskID:     taskID,
		Title:      title,
		Body:       body,
		OccurredOn: occurredOn,
		Source:     source,
		DedupKey:   dedupKey,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if dedupKey != "" {
		return store.UpsertProgressByDedupKey(ctx, entry)
	}
	return store.CreateProgress(ctx, entry)
}

type UpdateProgressInput struct {
	Title      *string `json:"title,omitempty"`
	Body       *string `json:"body,omitempty"`
	OccurredOn *string `json:"occurred_on,omitempty"`
}

func (s *Service) UpdateProgress(ctx context.Context, taskID, progressID string, in UpdateProgressInput) (domain.ProgressEntry, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.ProgressEntry{}, err
	}
	existing, err := store.GetProgress(ctx, taskID, progressID)
	if err != nil {
		return domain.ProgressEntry{}, err
	}
	title := existing.Title
	if in.Title != nil {
		title = strings.TrimSpace(*in.Title)
	}
	body := existing.Body
	if in.Body != nil {
		body = strings.TrimSpace(*in.Body)
	}
	if title == "" {
		if body == "" {
			return domain.ProgressEntry{}, fmt.Errorf("%w: 进展标题或正文不能同时为空", ErrValidation)
		}
		firstLine := strings.SplitN(body, "\n", 2)[0]
		title = truncateRunes(firstLine, 60)
	}
	occurredOn := existing.OccurredOn
	if in.OccurredOn != nil {
		if v := strings.TrimSpace(*in.OccurredOn); v != "" {
			occurredOn = v
		}
	}
	existing.Title = title
	existing.Body = body
	existing.OccurredOn = occurredOn
	if existing.Source == "auto_sync" || existing.Source == "auto_digest" || strings.HasPrefix(existing.DedupKey, "auto:") {
		existing.Source = "manual"
		existing.DedupKey = ""
		existing.EvidenceFingerprint = ""
	}
	existing.UpdatedAt = time.Now().UTC()
	return store.UpdateProgress(ctx, existing)
}

func (s *Service) DeleteProgress(ctx context.Context, taskID, progressID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteProgress(ctx, taskID, progressID)
}

func (s *Service) UploadAttachment(ctx context.Context, taskID, progressID, filename, mimeType string, content io.Reader) (domain.Attachment, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.Attachment{}, err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return domain.Attachment{}, err
	}
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "application/octet-stream"
	}
	return store.SaveAttachment(ctx, domain.Attachment{
		ID:         uuid.NewString(),
		TaskID:     taskID,
		ProgressID: strings.TrimSpace(progressID),
		Filename:   filename,
		MimeType:   mimeType,
		CreatedAt:  time.Now().UTC(),
	}, content)
}

func (s *Service) GetAttachment(ctx context.Context, attachmentID string) (domain.Attachment, string, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.Attachment{}, "", err
	}
	return store.GetAttachment(ctx, attachmentID)
}

func (s *Service) DeleteAttachment(ctx context.Context, taskID, attachmentID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteAttachment(ctx, taskID, attachmentID)
}

// --- Repo Bindings & Commits ---

type BindRepoInput struct {
	WorkstationID string `json:"workstation_id"`
	RepoName      string `json:"repo_name"`
	RepoPath      string `json:"repo_path"`
	BranchName    string `json:"branch_name"`
	RemoteURL     string `json:"remote_url"`
}

func (s *Service) BindRepo(ctx context.Context, taskID string, in BindRepoInput) (domain.RepoBinding, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.RepoBinding{}, err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return domain.RepoBinding{}, err
	}
	repoPath := strings.TrimSpace(in.RepoPath)
	repoName := strings.TrimSpace(in.RepoName)
	if repoName == "" && repoPath != "" {
		repoName = filepath.Base(repoPath)
	}
	branch := strings.TrimSpace(in.BranchName)
	if repoName == "" || branch == "" {
		return domain.RepoBinding{}, fmt.Errorf("%w: 仓库名称与分支名不能为空", ErrValidation)
	}
	return store.CreateRepoBinding(ctx, domain.RepoBinding{
		ID:            uuid.NewString(),
		TaskID:        taskID,
		WorkstationID: strings.TrimSpace(in.WorkstationID),
		RepoName:      repoName,
		RepoPath:      repoPath,
		BranchName:    branch,
		RemoteURL:     strings.TrimSpace(in.RemoteURL),
		CreatedAt:     time.Now().UTC(),
	})
}

func (s *Service) UnbindRepo(ctx context.Context, taskID, bindingID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteRepoBinding(ctx, taskID, bindingID)
}

func (s *Service) CommitCandidates(ctx context.Context, taskID string, limit int) ([]domain.CommitCandidate, []string, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return nil, nil, err
	}
	repos, err := store.ListRepoBindings(ctx, taskID)
	if err != nil {
		return nil, nil, err
	}
	candidates := make([]domain.CommitCandidate, 0)
	warnings := make([]string, 0)
	seen := map[string]bool{}

	for _, r := range repos {
		if r.RepoPath == "" {
			warnings = append(warnings, fmt.Sprintf("%s/%s 未配置本地仓库路径，请使用「拉取远端提交」获取 GitLab/GitHub 提交", r.RepoName, r.BranchName))
			continue
		}
		if _, statErr := os.Stat(r.RepoPath); statErr != nil {
			warnings = append(warnings, fmt.Sprintf("当前节点无法访问路径 %s（若位于远端工作节点，将在 Phase 3 由 lagrangian-agent 同步）", r.RepoPath))
			continue
		}
		commits, err := InspectBranchCommits(ctx, r.RepoPath, r.BranchName, cfg.Git.AuthorAliases, limit)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		for _, c := range commits {
			key := r.RepoName + ":" + c.SHA
			if seen[key] {
				continue
			}
			seen[key] = true
			cand := domain.CommitCandidate{
				RepoName:    r.RepoName,
				RepoPath:    r.RepoPath,
				BranchName:  r.BranchName,
				SHA:         c.SHA,
				Title:       c.Title,
				Author:      c.Author,
				CommittedAt: c.CommittedAt,
				PatchID:     c.PatchID,
			}
			if existing, err := store.GetCommitLinkByRepoSHA(ctx, r.RepoName, c.SHA); err == nil {
				cand.AlreadyBound = true
				cand.BoundTaskID = existing.TaskID
				cand.Superseded = existing.SupersededBy != ""
			}
			candidates = append(candidates, cand)
		}
	}
	return candidates, warnings, nil
}

type BindCommitInput struct {
	RepoName    string `json:"repo_name"`
	BranchName  string `json:"branch_name"`
	SHA         string `json:"sha"`
	Title       string `json:"title"`
	Author      string `json:"author"`
	CommittedAt string `json:"committed_at"`
	PatchID     string `json:"patch_id"`
	Source      string `json:"source"`
}

func (s *Service) BindCommits(ctx context.Context, taskID string, items []BindCommitInput) ([]domain.CommitLink, []string, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, nil, err
	}
	if _, err := store.GetTask(ctx, taskID); err != nil {
		return nil, nil, err
	}
	bound := make([]domain.CommitLink, 0, len(items))
	skipped := make([]string, 0)
	now := time.Now().UTC()

	for _, item := range items {
		repo := strings.TrimSpace(item.RepoName)
		sha := strings.TrimSpace(item.SHA)
		if repo == "" || sha == "" {
			skipped = append(skipped, "缺少仓库名或 SHA")
			continue
		}
		if existing, err := store.GetCommitLinkByRepoSHA(ctx, repo, sha); err == nil {
			if existing.SupersededBy != "" {
				skipped = append(skipped, fmt.Sprintf("%s 已被 rebase 替代为 %s，跳过绑定", shortSHA(sha), shortSHA(existing.SupersededBy)))
			} else {
				skipped = append(skipped, fmt.Sprintf("%s 已绑定，跳过重复关联", shortSHA(sha)))
			}
			continue
		}
		src := strings.TrimSpace(item.Source)
		if src == "" {
			src = "manual"
		}
		link, err := store.CreateCommitLink(ctx, domain.CommitLink{
			ID:          uuid.NewString(),
			TaskID:      taskID,
			RepoName:    repo,
			BranchName:  strings.TrimSpace(item.BranchName),
			SHA:         sha,
			Title:       strings.TrimSpace(item.Title),
			Author:      strings.TrimSpace(item.Author),
			CommittedAt: strings.TrimSpace(item.CommittedAt),
			PatchID:     strings.TrimSpace(item.PatchID),
			Source:      src,
			CreatedAt:   now,
		})
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s 绑定失败: %v", shortSHA(sha), err))
			continue
		}
		bound = append(bound, link)
	}
	return bound, skipped, nil
}

func (s *Service) UnbindCommit(ctx context.Context, taskID, commitID string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	return store.DeleteCommitLink(ctx, taskID, commitID)
}

// ReconcileTaskRebases checks active commits bound to taskID against current
// commits on the task's local bound branches. Only strict 1-to-1 patch-id matches
// are superseded automatically; same-title commits with distinct patches are preserved.
func (s *Service) ReconcileTaskRebases(ctx context.Context, taskID string) (domain.ReconcileResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.ReconcileResult{}, err
	}
	repos, err := store.ListRepoBindings(ctx, taskID)
	if err != nil {
		return domain.ReconcileResult{}, err
	}
	activeLinks, err := store.ListCommitLinks(ctx, taskID, false)
	if err != nil {
		return domain.ReconcileResult{}, err
	}

	res := domain.ReconcileResult{
		Replaced: []domain.ReconcileReplacement{},
		Warnings: []string{},
	}

	for _, repo := range repos {
		if repo.RepoPath == "" {
			continue
		}
		if _, statErr := os.Stat(repo.RepoPath); statErr != nil {
			continue
		}
		branchCommits, err := InspectBranchCommits(ctx, repo.RepoPath, repo.BranchName, cfg.Git.AuthorAliases, 200)
		if err != nil {
			res.Warnings = append(res.Warnings, err.Error())
			continue
		}
		res.ScannedBranches++

		liveBySHA := map[string]GitCommit{}
		liveByPatch := map[string][]GitCommit{}
		for _, c := range branchCommits {
			liveBySHA[c.SHA] = c
			if c.PatchID != "" {
				liveByPatch[c.PatchID] = append(liveByPatch[c.PatchID], c)
			}
		}

		missingByPatch := map[string][]domain.CommitLink{}
		for _, link := range activeLinks {
			if link.RepoName != repo.RepoName || link.PatchID == "" {
				continue
			}
			if _, stillPresent := liveBySHA[link.SHA]; stillPresent {
				continue
			}
			missingByPatch[link.PatchID] = append(missingByPatch[link.PatchID], link)
		}

		for patchID, missing := range missingByPatch {
			if len(missing) != 1 {
				continue
			}
			oldLink := missing[0]
			var newMatches []GitCommit
			for _, cand := range liveByPatch[patchID] {
				if cand.SHA == oldLink.SHA {
					continue
				}
				if _, err := store.GetCommitLinkByRepoSHA(ctx, repo.RepoName, cand.SHA); err == nil {
					continue
				}
				newMatches = append(newMatches, cand)
			}
			if len(newMatches) != 1 {
				continue
			}
			replacement := newMatches[0]
			newLink := domain.CommitLink{
				ID:          uuid.NewString(),
				TaskID:      taskID,
				RepoName:    repo.RepoName,
				BranchName:  repo.BranchName,
				SHA:         replacement.SHA,
				Title:       replacement.Title,
				Author:      replacement.Author,
				CommittedAt: replacement.CommittedAt,
				PatchID:     replacement.PatchID,
				Source:      "rebase",
				CreatedAt:   time.Now().UTC(),
			}
			if err := store.SupersedeCommit(ctx, oldLink.ID, newLink); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("归并 %s 失败: %v", shortSHA(oldLink.SHA), err))
				continue
			}
			res.Replaced = append(res.Replaced, domain.ReconcileReplacement{
				RepoName:   repo.RepoName,
				BranchName: repo.BranchName,
				OldSHA:     oldLink.SHA,
				NewSHA:     replacement.SHA,
				Title:      replacement.Title,
				PatchID:    patchID,
			})
		}
	}

	return res, nil
}

// --- Orbit Visualization Snapshot ---

func (s *Service) OrbitSnapshot(ctx context.Context) (domain.OrbitSnapshot, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	tasks, err := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	repos, err := store.ListAllRepoBindings(ctx)
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	activeCommits, err := store.CountActiveCommits(ctx)
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	workstations, err := store.ListWorkstationSummaries(ctx, WorkstationOnlineThreshold)
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	remoteLinks, err := store.ListAllRemoteLinks(ctx)
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	workspaceRepos, _ := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})
	projectSettings, _ := store.ListProjectSettings(ctx)
	compStatuses := s.liveComponentStatuses(ctx)

	statusColor := map[string]string{}
	statusLabel := map[string]string{}
	for _, st := range cfg.Workflow.TaskStatuses {
		statusColor[st.Key] = st.Color
		statusLabel[st.Key] = st.Label
	}

	nodes := make([]domain.OrbitNode, 0, len(tasks)+len(remoteLinks)+len(workspaceRepos)+len(repos)+len(compStatuses))
	edges := make([]domain.OrbitEdge, 0, len(remoteLinks)+len(repos))
	stats := domain.OrbitStats{
		TotalTasks:            len(tasks),
		BoundRepos:            len(repos),
		ActiveCommits:         activeCommits,
		ConnectedWorkstations: len(workstations),
		TotalComponents:       len(compStatuses),
	}

	issueKeysByTask := map[string][]string{}
	for _, rl := range remoteLinks {
		if rl.RemoteKind != "issue" {
			continue
		}
		if k := strings.ToUpper(strings.TrimSpace(rl.RemoteKey)); k != "" {
			issueKeysByTask[rl.TaskID] = append(issueKeysByTask[rl.TaskID], k)
		}
	}

	// Ring 1: Active / Blocked / Open Tasks
	activeTaskIDs := map[string]bool{}
	taskProductLine := map[string]string{}
	knownProductLines := map[string]string{} // lowercase -> canonical
	for _, t := range tasks {
		cat := cfg.StatusCategory(t.Status)
		if cat == "active" {
			stats.ActiveTasks++
		}
		if cat == "blocked" {
			stats.BlockedTasks++
		}
		if cat == "done" {
			continue
		}
		activeTaskIDs[t.ID] = true
		plName, plSource := inferTaskProductLine(t, issueKeysByTask[t.ID])
		taskProductLine[t.ID] = plName
		if plName != "" && plName != "未分组" {
			knownProductLines[strings.ToLower(plName)] = plName
		}
		color := statusColor[t.Status]
		if color == "" {
			color = "#58a6ff"
		}
		subtitle := statusLabel[t.Status]
		if t.NextAction != "" {
			subtitle += " · " + truncateRunes(t.NextAction, 28)
		}
		nodes = append(nodes, domain.OrbitNode{
			ID:       t.ID,
			Ring:     1,
			Kind:     "task",
			Label:    truncateRunes(t.Title, 24),
			Subtitle: subtitle,
			Status:   t.Status,
			Color:    color,
			Meta: map[string]string{
				"task_id":             t.ID,
				"priority":            t.Priority,
				"blocker":             t.Blocker,
				"product_line":        plName,
				"product_line_source": plSource,
				"joined_at":           formatOrbitTime(t.CreatedAt),
			},
		})
	}

	// Ring 2: Active tracked external issues (aligned with "工单跟踪": assigned to me, non-done, local_state=active)
	// Falls back to non-terminal remote_links only when no issue_tracker connection is enabled or reachable.
	type issueAgg struct {
		nodeID        string
		key           string
		title         string
		remoteState   string
		stateCategory string
		webURL        string
		connectionID  string
		taskIDs       []string
		taskSeen      map[string]bool
	}
	linkedTasksByIssue := map[string][]string{}
	issueJoinedAt := map[string]time.Time{}
	for _, rl := range remoteLinks {
		if rl.RemoteKind != "issue" {
			continue
		}
		key := strings.ToUpper(strings.TrimSpace(rl.RemoteKey))
		if key == "" {
			continue
		}
		if !rl.CreatedAt.IsZero() {
			if prev, ok := issueJoinedAt[key]; !ok || rl.CreatedAt.Before(prev) {
				issueJoinedAt[key] = rl.CreatedAt
			}
		}
		if !activeTaskIDs[rl.TaskID] {
			continue
		}
		linkedTasksByIssue[key] = append(linkedTasksByIssue[key], rl.TaskID)
	}
	if followups, ferr := store.ListIssueFollowups(ctx, "", ""); ferr == nil {
		for _, f := range followups {
			key := strings.ToUpper(strings.TrimSpace(f.IssueKey))
			if key == "" || f.CreatedAt.IsZero() {
				continue
			}
			if prev, ok := issueJoinedAt[key]; !ok || f.CreatedAt.Before(prev) {
				issueJoinedAt[key] = f.CreatedAt
			}
		}
	}

	issueMap := map[string]*issueAgg{}
	issueOrder := []string{}
	addLinkedTasks := func(agg *issueAgg, canon string) {
		for _, tid := range linkedTasksByIssue[canon] {
			if !agg.taskSeen[tid] {
				agg.taskSeen[tid] = true
				agg.taskIDs = append(agg.taskIDs, tid)
				edges = append(edges, domain.OrbitEdge{
					FromID: tid,
					ToID:   agg.nodeID,
					Kind:   "task_issue",
				})
			}
		}
	}

	liveIssues, hasEnabledTracker, liveOK := s.loadOrbitActiveTrackedIssues(ctx, store)
	if hasEnabledTracker && liveOK {
		for _, item := range liveIssues {
			key := strings.TrimSpace(item.Key)
			if key == "" {
				continue
			}
			canon := strings.ToUpper(key)
			if _, exists := issueMap[canon]; exists {
				continue
			}
			agg := &issueAgg{
				nodeID:        "issue:" + key,
				key:           key,
				title:         item.Title,
				remoteState:   item.RemoteState,
				stateCategory: item.StateCategory,
				webURL:        item.WebURL,
				connectionID:  item.ConnectionID,
				taskSeen:      map[string]bool{},
			}
			issueMap[canon] = agg
			issueOrder = append(issueOrder, canon)
			addLinkedTasks(agg, canon)
		}
	} else {
		for _, rl := range remoteLinks {
			if !activeTaskIDs[rl.TaskID] || rl.RemoteKind != "issue" {
				continue
			}
			if isTerminalIssueState(rl.RemoteState, rl.StateCategory) {
				continue
			}
			key := strings.TrimSpace(rl.RemoteKey)
			if key == "" {
				continue
			}
			canon := strings.ToUpper(key)
			agg, ok := issueMap[canon]
			if !ok {
				agg = &issueAgg{
					nodeID:        "issue:" + key,
					key:           key,
					title:         rl.Title,
					remoteState:   rl.RemoteState,
					stateCategory: rl.StateCategory,
					webURL:        rl.WebURL,
					connectionID:  rl.ConnectionID,
					taskSeen:      map[string]bool{},
				}
				issueMap[canon] = agg
				issueOrder = append(issueOrder, canon)
			}
			addLinkedTasks(agg, canon)
		}
	}
	sort.Strings(issueOrder)
	for _, canon := range issueOrder {
		agg := issueMap[canon]
		firstTask := ""
		if len(agg.taskIDs) > 0 {
			firstTask = agg.taskIDs[0]
		}
		meta := map[string]string{
			"issue_key":   agg.key,
			"remote_kind": "issue",
			"web_url":     agg.webURL,
			"task_id":     firstTask,
			"task_ids":    strings.Join(agg.taskIDs, ","),
		}
		if agg.stateCategory != "" {
			meta["state_category"] = agg.stateCategory
		}
		if agg.connectionID != "" {
			meta["connection_id"] = agg.connectionID
		}
		if jt, ok := issueJoinedAt[canon]; ok && !jt.IsZero() {
			meta["joined_at"] = formatOrbitTime(jt)
		}
		nodes = append(nodes, domain.OrbitNode{
			ID:       agg.nodeID,
			Ring:     2,
			Kind:     "issue",
			Label:    truncateRunes(agg.key, 20),
			Subtitle: truncateRunes(agg.title, 32),
			Status:   agg.remoteState,
			Color:    "#f59e0b",
			Meta:     meta,
		})
	}

	// Ring 3: All Projects (unified from workspace_repos catalog + task repo_bindings, default main branch)
	type projectAgg struct {
		nodeID              string
		canonKey            string
		name                string
		defaultBranch       string
		defaultBranchSource string
		hasRemoteDefault    bool
		repoPath            string
		sourceMode          string
		webURL              string
		status              string
		dirty               bool
		branchSet           map[string]bool
		joinedAt            time.Time
	}
	projectMap := map[string]*projectAgg{}
	aliasToCanon := map[string]string{}
	shortOwner := map[string]string{} // short repo name -> canonKey (empty string if ambiguous across orgs)
	projectOrder := []string{}
	registerProjectAliases := func(canon, name, remoteURL, webURL string) {
		aliasToCanon[canon] = canon
		if nl := strings.ToLower(strings.TrimSpace(name)); nl != "" {
			aliasToCanon[nl] = canon
		}
		for _, u := range []string{remoteURL, webURL} {
			if rp := extractGitRemoteRepoPath(u); rp != "" {
				aliasToCanon[rp] = canon
				if sn := shortRepoName(rp); sn != "" {
					if prev, ok := shortOwner[sn]; !ok {
						shortOwner[sn] = canon
					} else if prev != canon {
						shortOwner[sn] = "" // ambiguous across different repos
					}
				}
			}
		}
		if sn := shortRepoName(canon); sn != "" {
			if prev, ok := shortOwner[sn]; !ok {
				shortOwner[sn] = canon
			} else if prev != canon {
				shortOwner[sn] = ""
			}
		}
	}
	ensureProject := func(name, repoPath, remoteURL, webURL string) *projectAgg {
		n := strings.TrimSpace(name)
		if n == "" && strings.TrimSpace(repoPath) != "" {
			n = filepath.Base(strings.TrimRight(strings.TrimSpace(repoPath), "/"))
		}
		if n == "" {
			return nil
		}
		candidates := []string{strings.ToLower(n)}
		mirrorSlug, mirrorShort := normalizeMirrorRepoIdentity(n, repoPath)
		if mirrorSlug != "" {
			candidates = append(candidates, strings.ToLower(mirrorSlug))
		}
		if rp := extractGitRemoteRepoPath(remoteURL); rp != "" {
			candidates = append(candidates, rp)
		}
		if wp := extractGitRemoteRepoPath(webURL); wp != "" {
			candidates = append(candidates, wp)
		}
		for _, c := range candidates {
			if target, ok := aliasToCanon[c]; ok {
				if p, exists := projectMap[target]; exists {
					registerProjectAliases(target, n, remoteURL, webURL)
					return p
				}
			}
		}
		// Fallback: match unambiguous short name only when the existing project shares the same remote path or lacks a conflicting namespace
		shortLookup := shortRepoName(strings.ToLower(n))
		if mirrorShort != "" {
			shortLookup = strings.ToLower(mirrorShort)
		}
		if shortLookup != "" {
			if target := shortOwner[shortLookup]; target != "" {
				if p, exists := projectMap[target]; exists {
					registerProjectAliases(target, n, remoteURL, webURL)
					return p
				}
			}
		}
		if mirrorShort != "" && strings.Contains(repoPath, "repo-mirrors") {
			n = mirrorShort
		}

		canon := strings.ToLower(n)
		p := &projectAgg{
			nodeID:              "project:" + canon,
			canonKey:            canon,
			name:                n,
			defaultBranch:       "main",
			defaultBranchSource: "auto",
			repoPath:            strings.TrimSpace(repoPath),
			status:              "ready",
			branchSet:           map[string]bool{},
		}
		projectMap[canon] = p
		projectOrder = append(projectOrder, canon)
		registerProjectAliases(canon, n, remoteURL, webURL)
		return p
	}
	addCandidateBranch := func(p *projectAgg, raw string) {
		b := strings.TrimSpace(raw)
		if b == "" {
			return
		}
		b = strings.TrimPrefix(b, "origin/")
		if b != "" && b != "HEAD" {
			p.branchSet[b] = true
		}
	}

	for _, wr := range workspaceRepos {
		p := ensureProject(wr.Name, wr.RepoPath, wr.RemoteURL, wr.WebURL)
		if p == nil {
			continue
		}
		mode := wr.SourceMode
		if mode == "" {
			if strings.HasPrefix(wr.WorkstationID, "remote:") {
				mode = "remote_host"
			} else if strings.HasPrefix(wr.WorkstationID, "local:") {
				mode = "server_local"
			} else {
				mode = "workstation"
			}
		}
		inferred := inferOrbitMainBranch(wr)
		if mode == "remote_host" {
			p.defaultBranch = inferred
			p.hasRemoteDefault = true
		} else if !p.hasRemoteDefault {
			p.defaultBranch = inferred
		}
		addCandidateBranch(p, wr.Branch)
		for _, lb := range wr.LocalBranches {
			addCandidateBranch(p, lb)
		}
		for _, rb := range wr.RemoteBranches {
			addCandidateBranch(p, rb)
		}
		if wr.RepoPath != "" {
			p.repoPath = wr.RepoPath
		}
		p.sourceMode = mode
		if wr.WebURL != "" {
			p.webURL = wr.WebURL
		}
		if wr.Dirty {
			p.dirty = true
			p.status = "dirty"
		} else if p.sourceMode == "remote_host" && p.status == "ready" {
			p.status = "remote"
		}
		for _, ts := range []time.Time{wr.SyncedAt, wr.UpdatedAt} {
			if !ts.IsZero() && (p.joinedAt.IsZero() || ts.Before(p.joinedAt)) {
				p.joinedAt = ts
			}
		}
	}

	seenTaskProjEdge := map[string]bool{}
	for _, r := range repos {
		p := ensureProject(r.RepoName, r.RepoPath, r.RemoteURL, "")
		if p == nil {
			continue
		}
		if !r.CreatedAt.IsZero() && (p.joinedAt.IsZero() || r.CreatedAt.Before(p.joinedAt)) {
			p.joinedAt = r.CreatedAt
		}
		if p.repoPath == "" && r.RepoPath != "" {
			p.repoPath = r.RepoPath
		}
		addCandidateBranch(p, r.BranchName)
		if !p.hasRemoteDefault && p.defaultBranch == "main" && strings.EqualFold(strings.TrimSpace(r.BranchName), "master") {
			p.defaultBranch = "master"
		}
		if !activeTaskIDs[r.TaskID] {
			continue
		}
		br := strings.TrimSpace(r.BranchName)
		edgeKey := r.TaskID + "|" + p.nodeID + "|" + br
		if seenTaskProjEdge[edgeKey] {
			continue
		}
		seenTaskProjEdge[edgeKey] = true
		edges = append(edges, domain.OrbitEdge{
			FromID: r.TaskID,
			ToID:   p.nodeID,
			Kind:   "task_project",
			Branch: br,
		})
	}

	sort.Strings(projectOrder)
	for _, canon := range projectOrder {
		p := projectMap[canon]
		// Manual project-level main branch always takes highest priority
		if ps, ok := projectSettings[canon]; ok && strings.TrimSpace(ps.DefaultBranch) != "" {
			p.defaultBranch = strings.TrimSpace(ps.DefaultBranch)
			p.defaultBranchSource = "manual"
			addCandidateBranch(p, p.defaultBranch)
		}
		branchList := make([]string, 0, len(p.branchSet))
		for b := range p.branchSet {
			branchList = append(branchList, b)
		}
		sort.Strings(branchList)
		if len(branchList) > 200 {
			branchList = branchList[:200]
		}
		color := "#38bdf8"
		if p.dirty {
			color = "#f59e0b"
		} else if p.sourceMode == "remote_host" {
			color = "#818cf8"
		}
		nodes = append(nodes, domain.OrbitNode{
			ID:       p.nodeID,
			Ring:     3,
			Kind:     "project",
			Label:    p.name,
			Subtitle: p.defaultBranch,
			Status:   p.status,
			Color:    color,
			Meta: map[string]string{
				"repo_name":             p.name,
				"repo_path":             p.repoPath,
				"repo_group":            inferRepoGroup(p.repoPath),
				"default_branch":        p.defaultBranch,
				"default_branch_source": p.defaultBranchSource,
				"branches":              strings.Join(branchList, ","),
				"source_mode":           p.sourceMode,
				"web_url":               p.webURL,
				"joined_at":             formatOrbitTime(p.joinedAt),
			},
		})
	}

	// Ring 4: Connected Workstation Nodes + Pluggable Components
	compJoinedAt := map[string]time.Time{}
	if conns, cerr := store.ListConnections(ctx, ""); cerr == nil {
		for _, cn := range conns {
			if !cn.CreatedAt.IsZero() {
				compJoinedAt[cn.ID] = cn.CreatedAt
			}
		}
	}
	if kbs, kerr := store.ListKnowledgeBases(ctx); kerr == nil {
		for _, kb := range kbs {
			if !kb.CreatedAt.IsZero() {
				compJoinedAt[kb.ID] = kb.CreatedAt
			}
		}
	}
	for _, ws := range workstations {
		color := "#64748b"
		status := "offline"
		if ws.Online {
			color = "#38bdf8"
			status = "online"
		}
		nodes = append(nodes, domain.OrbitNode{
			ID:       "workstation:" + ws.ID,
			Ring:     4,
			Kind:     "component",
			Label:    ws.Name,
			Subtitle: fmt.Sprintf("%s/%s · %d 条对话索引", ws.OS, ws.Arch, ws.ThreadCount),
			Status:   status,
			Color:    color,
			Meta: map[string]string{
				"kind":           "workstation",
				"workstation_id": ws.ID,
				"os":             ws.OS,
				"arch":           ws.Arch,
				"agent_version":  ws.AgentVersion,
				"joined_at":      formatOrbitTime(ws.CreatedAt),
			},
		})
	}
	for _, c := range compStatuses {
		if c.Enabled {
			stats.EnabledComponents++
		}
		color := "#475569"
		switch c.State {
		case components.HealthReady:
			color = "#34d399"
		case components.HealthPlanned:
			color = "#a78bfa"
		case components.HealthDegraded:
			color = "#fb923c"
		}
		meta := map[string]string{
			"kind":   string(c.Kind),
			"driver": c.Driver,
		}
		if jt, ok := compJoinedAt[c.ID]; ok && !jt.IsZero() {
			meta["joined_at"] = formatOrbitTime(jt)
		}
		nodes = append(nodes, domain.OrbitNode{
			ID:       c.ID,
			Ring:     4,
			Kind:     "component",
			Label:    c.Name,
			Subtitle: c.Detail,
			Status:   string(c.State),
			Color:    color,
			Meta:     meta,
		})
	}

	// Propagate product-line membership from Ring 1 tasks onto Ring 2 issues & Ring 3 projects
	nodeProductLines := map[string]map[string]bool{}
	addNodePL := func(nodeID, pl string) {
		if nodeID == "" || pl == "" {
			return
		}
		if nodeProductLines[nodeID] == nil {
			nodeProductLines[nodeID] = map[string]bool{}
		}
		nodeProductLines[nodeID][pl] = true
	}
	for _, e := range edges {
		if pl := taskProductLine[e.FromID]; pl != "" {
			addNodePL(e.ToID, pl)
		}
	}
	for i := range nodes {
		if nodes[i].Ring != 2 && nodes[i].Ring != 3 {
			continue
		}
		if nodes[i].Meta == nil {
			nodes[i].Meta = map[string]string{}
		}
		if nodes[i].Ring == 2 && len(nodeProductLines[nodes[i].ID]) == 0 {
			if ik := strings.TrimSpace(nodes[i].Meta["issue_key"]); ik != "" {
				if dash := strings.IndexByte(ik, '-'); dash > 0 {
					prefix := strings.ToLower(ik[:dash])
					if canon, ok := knownProductLines[prefix]; ok {
						addNodePL(nodes[i].ID, canon)
					}
				}
			}
		}
		if set := nodeProductLines[nodes[i].ID]; len(set) > 0 {
			pls := make([]string, 0, len(set))
			for pl := range set {
				pls = append(pls, pl)
			}
			sort.Strings(pls)
			nodes[i].Meta["product_lines"] = strings.Join(pls, ",")
		}
	}

	return domain.OrbitSnapshot{
		CenterLabel: "Lagrangian Core",
		Mode:        cfg.Server.Mode,
		HostOS:      runtime.GOOS + "/" + runtime.GOARCH,
		Nodes:       nodes,
		Edges:       edges,
		Stats:       stats,
	}, nil
}

var (
	reBracketedProductPrefix = regexp.MustCompile(`^[\[\(【（]([A-Za-z][A-Za-z0-9_-]{1,15})[\]\)】）]`)
	reColonProductPrefix     = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_-]{1,15})\s*[:：]\s*`)
	reVersionedProductPrefix = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_-]{1,15}?)(?:\s*v?\d+\.\d+)`)
	rePureLatinWord          = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{1,23}$`)
)

func inferTaskProductLine(t domain.Task, linkedIssueKeys []string) (string, string) {
	if manual := strings.TrimSpace(t.ProductLine); manual != "" {
		return manual, "manual"
	}
	if t.AutoScope != nil && len(t.AutoScope.IssuePrefixes) > 0 {
		if p := strings.ToUpper(strings.TrimSpace(t.AutoScope.IssuePrefixes[0])); p != "" {
			return p, "auto"
		}
	}
	title := strings.TrimSpace(t.Title)
	for _, re := range []*regexp.Regexp{reBracketedProductPrefix, reColonProductPrefix, reVersionedProductPrefix} {
		if m := re.FindStringSubmatch(title); len(m) == 2 {
			tok := strings.TrimRight(m[1], "-_")
			if tok != "" {
				return tok, "auto"
			}
		}
	}
	if rePureLatinWord.MatchString(title) {
		return title, "auto"
	}
	for _, k := range linkedIssueKeys {
		if isPlaceholderIssueKey(k) {
			continue
		}
		if dash := strings.IndexByte(k, '-'); dash > 0 {
			return strings.ToUpper(k[:dash]), "auto"
		}
	}
	return "未分组", "auto"
}

func inferRepoGroup(repoPath string) string {
	p := strings.Trim(strings.TrimSpace(repoPath), "/")
	if p == "" || strings.HasPrefix(repoPath, "/") {
		return "local"
	}
	if slash := strings.IndexByte(p, '/'); slash > 0 {
		return p[:slash]
	}
	return "default"
}

func inferOrbitMainBranch(r domain.WorkspaceRepo) string {
	if (r.SourceMode == "remote_host" || strings.HasPrefix(r.WorkstationID, "remote:")) && strings.TrimSpace(r.Branch) != "" {
		return strings.TrimSpace(r.Branch)
	}
	candidates := make([]string, 0, len(r.RemoteBranches)+len(r.LocalBranches))
	candidates = append(candidates, r.RemoteBranches...)
	candidates = append(candidates, r.LocalBranches...)
	for _, want := range []string{"main", "master"} {
		for _, b := range candidates {
			clean := strings.TrimSpace(b)
			if clean == want || strings.HasSuffix(clean, "/"+want) {
				return want
			}
		}
	}
	if strings.TrimSpace(r.Branch) != "" {
		return strings.TrimSpace(r.Branch)
	}
	return "main"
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
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max-1]) + "…"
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

func (s *Service) invalidateOrbitIssuesCache() {
	s.mu.Lock()
	s.orbitIssuesAt = time.Time{}
	s.mu.Unlock()
}

func (s *Service) loadOrbitActiveTrackedIssues(ctx context.Context, store *storage.Store) ([]orbitTrackedIssue, bool, bool) {
	conns, err := store.ListConnections(ctx, "issue_tracker")
	if err != nil {
		return nil, false, false
	}
	var enabled []domain.IntegrationConnection
	for _, c := range conns {
		if c.Enabled {
			enabled = append(enabled, c)
		}
	}
	if len(enabled) == 0 {
		return nil, false, false
	}

	s.mu.RLock()
	if !s.orbitIssuesAt.IsZero() && time.Since(s.orbitIssuesAt) < orbitIssuesCacheTTL {
		cached := append([]orbitTrackedIssue(nil), s.orbitIssuesCache...)
		s.mu.RUnlock()
		return cached, true, true
	}
	stale := append([]orbitTrackedIssue(nil), s.orbitIssuesCache...)
	hasStale := !s.orbitIssuesAt.IsZero()
	s.mu.RUnlock()

	var out []orbitTrackedIssue
	seen := map[string]bool{}
	anyOK := false
	for _, conn := range enabled {
		qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		issues, qErr := s.SearchIssues(qCtx, conn.ID, components.IssueQuery{
			Assignee:    "me",
			ExcludeDone: true,
		})
		cancel()
		if qErr != nil {
			continue
		}
		anyOK = true
		for _, item := range issues {
			if item.LocalState != "active" {
				continue
			}
			key := strings.TrimSpace(item.Key)
			canon := strings.ToUpper(key)
			if key == "" || seen[canon] {
				continue
			}
			seen[canon] = true
			out = append(out, orbitTrackedIssue{
				Key:           key,
				Title:         item.Title,
				RemoteState:   item.Status,
				StateCategory: item.StatusCategory,
				WebURL:        item.WebURL,
				ConnectionID:  conn.ID,
			})
		}
	}
	if anyOK {
		s.mu.Lock()
		s.orbitIssuesCache = append([]orbitTrackedIssue(nil), out...)
		s.orbitIssuesAt = time.Now()
		s.mu.Unlock()
		return out, true, true
	}
	if hasStale {
		return stale, true, true
	}
	return nil, true, false
}

// isTerminalIssueState evaluates issue completion using the protocol-neutral
// state_category normalized by L2 issue tracker adapters ("done" / "in_progress" / "todo"),
// falling back only to universal English protocol tokens for legacy rows.
func isTerminalIssueState(state, stateCategory string) bool {
	switch strings.ToLower(strings.TrimSpace(stateCategory)) {
	case "done":
		return true
	case "todo", "in_progress":
		return false
	}
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "done", "closed", "resolved", "verified", "rejected", "canceled", "cancelled", "won't fix", "wontfix":
		return true
	default:
		return false
	}
}

// extractGitRemoteRepoPath normalizes HTTPS / SSH / SCP-style Git URLs into
// lowercase "owner/repo" (or "group/subgroup/repo") paths without ".git".
func extractGitRemoteRepoPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".git")
	if idx := strings.Index(s, "://"); idx >= 0 {
		rest := s[idx+3:]
		slash := strings.Index(rest, "/")
		if slash < 0 {
			return ""
		}
		s = rest[slash+1:]
	} else if colon := strings.Index(s, ":"); colon >= 0 && strings.Contains(s[:colon], "@") {
		s = s[colon+1:]
	}
	s = strings.Trim(strings.ToLower(strings.TrimSpace(s)), "/")
	if !strings.Contains(s, "/") {
		return ""
	}
	return s
}

func formatOrbitTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func shortRepoName(pathOrName string) string {
	s := strings.Trim(strings.TrimSpace(pathOrName), "/")
	s = strings.TrimSuffix(s, ".git")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

// normalizeMirrorRepoIdentity recovers the original "group/repo" slug and short
// repository name from managed repo-mirrors directory names where "/" was
// encoded as "__" (e.g. ".../repo-mirrors/org__service" -> "org/service", "service").
func normalizeMirrorRepoIdentity(name, repoPath string) (slug string, shortName string) {
	raw := strings.TrimSpace(name)
	if raw == "" && strings.TrimSpace(repoPath) != "" {
		raw = filepath.Base(strings.TrimRight(strings.TrimSpace(repoPath), "/"))
	}
	if !strings.Contains(raw, "__") {
		return "", ""
	}
	parts := strings.Split(raw, "__")
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) < 2 {
		return "", ""
	}
	return strings.Join(clean, "/"), clean[len(clean)-1]
}
