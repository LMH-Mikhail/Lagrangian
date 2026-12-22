// Package config manages the external YAML configuration for Lagrangian.
// Zero personal data or environment-specific paths are hardcoded.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/platform/paths"
	"gopkg.in/yaml.v3"
)

const CurrentVersion = 1

type Config struct {
	Version    int              `yaml:"version" json:"version"`
	Server     ServerConfig     `yaml:"server" json:"server"`
	Storage    StorageConfig    `yaml:"storage" json:"storage"`
	Workflow   WorkflowConfig   `yaml:"workflow" json:"workflow"`
	Git        GitConfig        `yaml:"git" json:"git"`
	Components     ComponentsConfig     `yaml:"components" json:"components"`
	Orbit          OrbitConfig          `yaml:"orbit,omitempty" json:"orbit"`
	ProgressDigest       ProgressDigestConfig       `yaml:"progress_digest,omitempty" json:"progress_digest"`
	AutoTriage           AutoTriageConfig           `yaml:"auto_triage,omitempty" json:"auto_triage"`
	WorkflowTemplateSync WorkflowTemplateSyncConfig `yaml:"workflow_template_sync,omitempty" json:"workflow_template_sync"`
}

// WorkflowTemplateSyncConfig controls one-way synchronization of verified
// execution templates from a configured Knowledge Base directory (L3 policy).
type WorkflowTemplateSyncConfig struct {
	Enabled               bool   `yaml:"enabled" json:"enabled"`
	KnowledgeBaseID       string `yaml:"knowledge_base_id,omitempty" json:"knowledge_base_id,omitempty"`
	PathPrefix            string `yaml:"path_prefix,omitempty" json:"path_prefix,omitempty"`
	RequireVerifiedStatus bool   `yaml:"require_verified_status" json:"require_verified_status"`
	HideBuiltinTemplates  bool   `yaml:"hide_builtin_templates" json:"hide_builtin_templates"`
}

func DefaultWorkflowTemplateSyncConfig() WorkflowTemplateSyncConfig {
	return WorkflowTemplateSyncConfig{
		Enabled:               false,
		KnowledgeBaseID:       "",
		PathPrefix:            "Workflows/",
		RequireVerifiedStatus: true,
		HideBuiltinTemplates:  false,
	}
}

func (w *WorkflowTemplateSyncConfig) normalize() {
	w.KnowledgeBaseID = strings.TrimSpace(w.KnowledgeBaseID)
	w.PathPrefix = strings.TrimSpace(strings.ReplaceAll(w.PathPrefix, "\\", "/"))
	w.PathPrefix = strings.TrimLeft(w.PathPrefix, "/")
	if w.PathPrefix == "" {
		w.PathPrefix = "Workflows/"
	} else if !strings.HasSuffix(w.PathPrefix, "/") {
		w.PathPrefix += "/"
	}
}

// AutoTriageConfig controls zero-manual activity triage, subtask syncing,
// and debounced live snapshot maintenance (L3 user policy, neutral defaults).
type AutoTriageConfig struct {
	Enabled                   bool   `yaml:"enabled" json:"enabled"`
	DebounceMinutes           int    `yaml:"debounce_minutes" json:"debounce_minutes"`
	AutoCreateDeliverableTask bool   `yaml:"auto_create_deliverable_task" json:"auto_create_deliverable_task"`
	SupportBucketEnabled      bool   `yaml:"support_bucket_enabled" json:"support_bucket_enabled"`
	SupportBucketTaskID       string `yaml:"support_bucket_task_id,omitempty" json:"support_bucket_task_id,omitempty"`
	SupportBucketTitle        string `yaml:"support_bucket_title,omitempty" json:"support_bucket_title,omitempty"`
	AutoIgnoreNoise           bool   `yaml:"auto_ignore_noise" json:"auto_ignore_noise"`
	AutoUpdateTaskStatus      bool   `yaml:"auto_update_task_status" json:"auto_update_task_status"`
	LLMRoute                  string `yaml:"llm_route,omitempty" json:"llm_route,omitempty"`
}

func DefaultAutoTriageConfig() AutoTriageConfig {
	return AutoTriageConfig{
		Enabled:                   true,
		DebounceMinutes:           15,
		AutoCreateDeliverableTask: true,
		SupportBucketEnabled:      true,
		SupportBucketTitle:        "Support & Triage",
		AutoIgnoreNoise:           true,
		AutoUpdateTaskStatus:      true,
		LLMRoute:                  "digest",
	}
}

func (a *AutoTriageConfig) normalize() {
	if a.DebounceMinutes <= 0 {
		a.DebounceMinutes = 15
	}
	if a.DebounceMinutes > 1440 {
		a.DebounceMinutes = 1440
	}
	a.SupportBucketTaskID = strings.TrimSpace(a.SupportBucketTaskID)
	a.SupportBucketTitle = strings.TrimSpace(a.SupportBucketTitle)
	if a.SupportBucketTitle == "" {
		a.SupportBucketTitle = "Support & Triage"
	}
	a.LLMRoute = strings.TrimSpace(a.LLMRoute)
	if a.LLMRoute == "" {
		a.LLMRoute = "digest"
	}
}

// ProgressDigestConfig controls automatic task progress drafting and AI summarization.
type ProgressDigestConfig struct {
	Enabled        bool     `yaml:"enabled" json:"enabled"`
	AutoDraft      bool     `yaml:"auto_draft" json:"auto_draft"`                 // roll rule-based daytime draft on new activity
	DailyTime      string   `yaml:"daily_time,omitempty" json:"daily_time"`       // legacy single "HH:MM", kept in sync with daily_times[0]
	DailyTimes     []string `yaml:"daily_times,omitempty" json:"daily_times"`     // one or more local "HH:MM" times, e.g. ["12:00", "18:30"]
	OnStatusChange bool     `yaml:"on_status_change" json:"on_status_change"`     // auto-trigger AI digest on task status change
	Template       string   `yaml:"template,omitempty" json:"template,omitempty"` // optional custom Markdown outline/instructions
}

func DefaultProgressDigestConfig() ProgressDigestConfig {
	return ProgressDigestConfig{
		Enabled:        true,
		AutoDraft:      true,
		DailyTime:      "18:30",
		OnStatusChange: true,
	}
}

// EffectiveDailyTimes returns the deduplicated, sorted list of local HH:MM digest times.
func (p ProgressDigestConfig) EffectiveDailyTimes() []string {
	seen := make(map[string]struct{}, len(p.DailyTimes)+1)
	out := make([]string, 0, len(p.DailyTimes)+1)
	for _, raw := range p.DailyTimes {
		dt := strings.TrimSpace(raw)
		if dt == "" {
			continue
		}
		if _, ok := seen[dt]; ok {
			continue
		}
		seen[dt] = struct{}{}
		out = append(out, dt)
	}
	if len(out) == 0 {
		dt := strings.TrimSpace(p.DailyTime)
		if dt == "" {
			dt = "18:30"
		}
		out = append(out, dt)
	}
	sort.Strings(out)
	return out
}

// MatchesTime reports whether hhmm (local "HH:MM") matches any configured daily digest time.
func (p ProgressDigestConfig) MatchesTime(hhmm string) bool {
	target := strings.TrimSpace(hhmm)
	if target == "" {
		return false
	}
	for _, dt := range p.EffectiveDailyTimes() {
		if dt == target {
			return true
		}
	}
	return false
}

func (p *ProgressDigestConfig) normalize() {
	times := p.EffectiveDailyTimes()
	p.DailyTimes = times
	p.DailyTime = times[0]
	p.Template = strings.TrimSpace(p.Template)
}

// OrbitSectorConfig controls per-sector ring layering on the Orbit Star Map.
type OrbitSectorConfig struct {
	RingCount      int            `yaml:"ring_count" json:"ring_count"`
	RingCapacities []int          `yaml:"ring_capacities" json:"ring_capacities"`
	SortOrder      string         `yaml:"sort_order" json:"sort_order"` // "newest_first" | "oldest_first"
	NodeRings      map[string]int `yaml:"node_rings,omitempty" json:"node_rings,omitempty"`
}

// OrbitConfig stores user-customizable ring layering settings across all 5 orbit sectors.
type OrbitConfig struct {
	Sectors map[string]OrbitSectorConfig `yaml:"sectors,omitempty" json:"sectors"`
}

var OrbitSectorKeys = []string{"tasks", "products", "components", "repos", "issues"}

func defaultOrbitRingCapacities(ringCount int) []int {
	base := []int{4, 8, 12, 16, 20}
	out := make([]int, ringCount)
	for i := 0; i < ringCount; i++ {
		if i < len(base) {
			out[i] = base[i]
		} else {
			out[i] = 20
		}
	}
	return out
}

func DefaultOrbitSectorConfig() OrbitSectorConfig {
	return OrbitSectorConfig{
		RingCount:      2,
		RingCapacities: defaultOrbitRingCapacities(2),
		SortOrder:      "newest_first",
		NodeRings:      map[string]int{},
	}
}

func DefaultOrbitConfig() OrbitConfig {
	sectors := make(map[string]OrbitSectorConfig, len(OrbitSectorKeys))
	for _, k := range OrbitSectorKeys {
		sectors[k] = DefaultOrbitSectorConfig()
	}
	return OrbitConfig{Sectors: sectors}
}

type ServerConfig struct {
	Mode        string `yaml:"mode" json:"mode"`                     // "standalone" | "server"
	Host        string `yaml:"host,omitempty" json:"host,omitempty"` // Optional override; empty derives from mode
	Port        int    `yaml:"port" json:"port"`
	AuthEnabled bool   `yaml:"auth_enabled" json:"auth_enabled"`
	APITokenRef string `yaml:"api_token_ref" json:"api_token_ref"`
}

// EffectiveHost returns the listen host derived from Mode unless explicitly overridden.
func (s ServerConfig) EffectiveHost() string {
	if h := strings.TrimSpace(s.Host); h != "" {
		return h
	}
	if s.Mode == "server" {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

type StorageConfig struct {
	DataDir        string `yaml:"data_dir" json:"data_dir"`
	DBPath         string `yaml:"db_path" json:"db_path"`
	AttachmentsDir string `yaml:"attachments_dir" json:"attachments_dir"`
}

type StatusSpec struct {
	Key      string `yaml:"key" json:"key"`
	Label    string `yaml:"label" json:"label"`
	Category string `yaml:"category" json:"category"` // "todo" | "active" | "blocked" | "done"
	Color    string `yaml:"color" json:"color"`
}

type WorkflowConfig struct {
	TaskStatuses []StatusSpec `yaml:"task_statuses" json:"task_statuses"`
}

type GitConfig struct {
	AuthorAliases       []string `yaml:"author_aliases" json:"author_aliases"`
	AutoReconcileRebase bool     `yaml:"auto_reconcile_rebase" json:"auto_reconcile_rebase"`
	BaseBranchPatterns  []string `yaml:"base_branch_patterns,omitempty" json:"base_branch_patterns,omitempty"`
}

// ComponentSlot is a generic declarative slot for pluggable components
// activated across Phases 2-4.
type ComponentSlot struct {
	ID        string            `yaml:"id" json:"id"`
	Name      string            `yaml:"name" json:"name"`
	Driver    string            `yaml:"driver" json:"driver"`
	Enabled   bool              `yaml:"enabled" json:"enabled"`
	SecretRef string            `yaml:"secret_ref,omitempty" json:"secret_ref,omitempty"`
	Options   map[string]string `yaml:"options,omitempty" json:"options,omitempty"`
}

type MCPConfig struct {
	Enabled    bool   `yaml:"enabled" json:"enabled"`
	Transport  string `yaml:"transport" json:"transport"` // "stdio" | "http_sse"
	AllowWrite bool   `yaml:"allow_write" json:"allow_write"`
}

type RunnerConfig struct {
	Enabled          bool   `yaml:"enabled" json:"enabled"`
	EnableAutoPickup bool   `yaml:"enable_auto_pickup" json:"enable_auto_pickup"` // Hidden internal flag, default false
	MaxConcurrent    int    `yaml:"max_concurrent" json:"max_concurrent"`
	DefaultWindow    string `yaml:"default_window,omitempty" json:"default_window,omitempty"`
	WorktreeBaseDir  string `yaml:"worktree_base_dir,omitempty" json:"worktree_base_dir,omitempty"`
	NotifyBotRole    string `yaml:"notify_bot_role,omitempty" json:"notify_bot_role,omitempty"`
	AskWindow        string `yaml:"ask_window,omitempty" json:"ask_window,omitempty"`           // e.g. "09:30-00:30"; empty = always immediate
	AskDigestTime    string `yaml:"ask_digest_time,omitempty" json:"ask_digest_time,omitempty"` // e.g. "09:30"; daily flush time for deferred questions
}

type ComponentsConfig struct {
	CodeHosts      []ComponentSlot `yaml:"code_hosts" json:"code_hosts"`
	IssueTrackers  []ComponentSlot `yaml:"issue_trackers" json:"issue_trackers"`
	Bots           []ComponentSlot `yaml:"bots" json:"bots"`
	AgentSources   []ComponentSlot `yaml:"agent_sources" json:"agent_sources"`
	LLMProviders   []ComponentSlot `yaml:"llm_providers" json:"llm_providers"`
	KnowledgeBases []ComponentSlot `yaml:"knowledge_bases" json:"knowledge_bases"`
	MCP            MCPConfig       `yaml:"mcp" json:"mcp"`
	Runner         RunnerConfig    `yaml:"runner" json:"runner"`
}

// Default returns a clean, portable baseline configuration with zero personal data.
func Default(layout paths.Layout) Config {
	return Config{
		Version: CurrentVersion,
		Server: ServerConfig{
			Mode:        "standalone",
			Port:        19000,
			AuthEnabled: false,
		},
		Storage: StorageConfig{
			DataDir:        layout.DataDir,
			DBPath:         layout.DBPath,
			AttachmentsDir: layout.AttachmentsDir,
		},
		Workflow: WorkflowConfig{
			TaskStatuses: DefaultStatuses(),
		},
		Git: GitConfig{
			AuthorAliases:       []string{},
			AutoReconcileRebase: true,
			BaseBranchPatterns:  []string{},
		},
		Components: ComponentsConfig{
			CodeHosts:      []ComponentSlot{},
			IssueTrackers:  []ComponentSlot{},
			Bots:           []ComponentSlot{},
			AgentSources:   []ComponentSlot{},
			LLMProviders:   []ComponentSlot{},
			KnowledgeBases: []ComponentSlot{},
			MCP: MCPConfig{
				Enabled:    false,
				Transport:  "http_sse",
				AllowWrite: false,
			},
			Runner: RunnerConfig{
				Enabled:          true,
				EnableAutoPickup: false,
				MaxConcurrent:    1,
				DefaultWindow:    "",
				NotifyBotRole:    "report",
				AskWindow:        "",
				AskDigestTime:    "09:30",
			},
		},
		Orbit:                DefaultOrbitConfig(),
		ProgressDigest:       DefaultProgressDigestConfig(),
		AutoTriage:           DefaultAutoTriageConfig(),
		WorkflowTemplateSync: DefaultWorkflowTemplateSyncConfig(),
	}
}

func DefaultStatuses() []StatusSpec {
	return []StatusSpec{
		{Key: "backlog", Label: "待规划", Category: "todo", Color: "#8b949e"},
		{Key: "ready", Label: "就绪", Category: "todo", Color: "#58a6ff"},
		{Key: "in_progress", Label: "进行中", Category: "active", Color: "#3fb950"},
		{Key: "blocked", Label: "阻塞中", Category: "blocked", Color: "#f85149"},
		{Key: "in_review", Label: "待验收", Category: "active", Color: "#d29922"},
		{Key: "done", Label: "已完成", Category: "done", Color: "#a371f7"},
		{Key: "canceled", Label: "已取消", Category: "done", Color: "#6e7681"},
	}
}

// Load reads config from filePath and normalizes empty defaults against layout.
// Returns (cfg, exists, err). When exists is false, cfg holds Default(layout).
func Load(filePath string, layout paths.Layout) (Config, bool, error) {
	cfg := Default(layout)
	raw, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, false, nil
		}
		return cfg, false, fmt.Errorf("read config %s: %w", filePath, err)
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return cfg, true, fmt.Errorf("parse yaml config %s: %w", filePath, err)
	}
	cfg.Normalize(layout)
	if err := cfg.Validate(); err != nil {
		return cfg, true, err
	}
	return cfg, true, nil
}

// Save writes cfg atomically to filePath.
func Save(filePath string, cfg Config, layout paths.Layout) error {
	cfg.Normalize(layout)
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	data, err := yaml.Marshal(&cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	tmp := filePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write temp config: %w", err)
	}
	return os.Rename(tmp, filePath)
}

func (c *Config) Normalize(layout paths.Layout) {
	if c.Version == 0 {
		c.Version = CurrentVersion
	}
	if c.Server.Mode == "" {
		c.Server.Mode = "standalone"
	}
	c.Server.Host = strings.TrimSpace(c.Server.Host)
	if c.Server.Port == 0 {
		c.Server.Port = 19000
	}
	if c.Storage.DataDir == "" {
		c.Storage.DataDir = layout.DataDir
	}
	if c.Storage.DBPath == "" {
		c.Storage.DBPath = filepath.Join(c.Storage.DataDir, "lagrangian.sqlite")
	}
	if c.Storage.AttachmentsDir == "" {
		c.Storage.AttachmentsDir = filepath.Join(c.Storage.DataDir, "attachments")
	}
	if len(c.Workflow.TaskStatuses) == 0 {
		c.Workflow.TaskStatuses = DefaultStatuses()
	}
	if c.Git.AuthorAliases == nil {
		c.Git.AuthorAliases = []string{}
	}
	if c.Git.BaseBranchPatterns == nil {
		c.Git.BaseBranchPatterns = []string{}
	}
	if c.Components.CodeHosts == nil {
		c.Components.CodeHosts = []ComponentSlot{}
	}
	if c.Components.IssueTrackers == nil {
		c.Components.IssueTrackers = []ComponentSlot{}
	}
	if c.Components.Bots == nil {
		c.Components.Bots = []ComponentSlot{}
	}
	if c.Components.AgentSources == nil {
		c.Components.AgentSources = []ComponentSlot{}
	}
	if c.Components.LLMProviders == nil {
		c.Components.LLMProviders = []ComponentSlot{}
	}
	if c.Components.KnowledgeBases == nil {
		c.Components.KnowledgeBases = []ComponentSlot{}
	}
	if c.Components.MCP.Transport == "" {
		c.Components.MCP.Transport = "http_sse"
	}
	c.normalizeOrbit()
	c.ProgressDigest.normalize()
	c.AutoTriage.normalize()
	c.WorkflowTemplateSync.normalize()
}

func (c *Config) normalizeOrbit() {
	if c.Orbit.Sectors == nil {
		c.Orbit.Sectors = make(map[string]OrbitSectorConfig, len(OrbitSectorKeys))
	}
	validKey := make(map[string]bool, len(OrbitSectorKeys))
	for _, k := range OrbitSectorKeys {
		validKey[k] = true
	}
	for k := range c.Orbit.Sectors {
		if !validKey[k] {
			delete(c.Orbit.Sectors, k)
		}
	}
	for _, k := range OrbitSectorKeys {
		sc, ok := c.Orbit.Sectors[k]
		if !ok {
			c.Orbit.Sectors[k] = DefaultOrbitSectorConfig()
			continue
		}
		if sc.RingCount < 1 {
			sc.RingCount = 2
		} else if sc.RingCount > 5 {
			sc.RingCount = 5
		}
		defs := defaultOrbitRingCapacities(sc.RingCount)
		caps := make([]int, sc.RingCount)
		for i := 0; i < sc.RingCount; i++ {
			if i < len(sc.RingCapacities) && sc.RingCapacities[i] >= 1 {
				caps[i] = sc.RingCapacities[i]
			} else {
				caps[i] = defs[i]
			}
			if caps[i] > 100 {
				caps[i] = 100
			}
		}
		sc.RingCapacities = caps
		if sc.SortOrder != "oldest_first" {
			sc.SortOrder = "newest_first"
		}
		cleanNodes := make(map[string]int, len(sc.NodeRings))
		for nid, r := range sc.NodeRings {
			id := strings.TrimSpace(nid)
			if id == "" || r < 1 {
				continue
			}
			if r > sc.RingCount {
				r = sc.RingCount
			}
			cleanNodes[id] = r
		}
		sc.NodeRings = cleanNodes
		c.Orbit.Sectors[k] = sc
	}
}

func (c Config) Validate() error {
	if c.Server.Mode != "standalone" && c.Server.Mode != "server" {
		return fmt.Errorf("invalid server.mode %q: must be standalone or server", c.Server.Mode)
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server.port %d: must be in 1..65535", c.Server.Port)
	}
	seen := map[string]bool{}
	for _, st := range c.Workflow.TaskStatuses {
		key := strings.TrimSpace(st.Key)
		if key == "" {
			return errors.New("workflow.task_statuses contains empty key")
		}
		if seen[key] {
			return fmt.Errorf("duplicate workflow status key %q", key)
		}
		seen[key] = true
	}
	for _, dt := range c.ProgressDigest.EffectiveDailyTimes() {
		if err := validateHHMM(dt); err != nil {
			return fmt.Errorf("invalid progress_digest.daily_times %q: %w", dt, err)
		}
	}
	return nil
}

func validateHHMM(dt string) error {
	parts := strings.Split(dt, ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return errors.New("expected HH:MM")
	}
	if parts[0][0] < '0' || parts[0][0] > '9' || parts[0][1] < '0' || parts[0][1] > '9' ||
		parts[1][0] < '0' || parts[1][0] > '9' || parts[1][1] < '0' || parts[1][1] > '9' {
		return errors.New("expected 00:00..23:59")
	}
	h := (int(parts[0][0]-'0') * 10) + int(parts[0][1]-'0')
	m := (int(parts[1][0]-'0') * 10) + int(parts[1][1]-'0')
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return errors.New("expected 00:00..23:59")
	}
	return nil
}

// HasStatus reports whether key exists in the configured workflow statuses.
func (c Config) HasStatus(key string) bool {
	for _, st := range c.Workflow.TaskStatuses {
		if st.Key == key {
			return true
		}
	}
	return false
}

// StatusCategory returns the category ("todo"|"active"|"blocked"|"done") for key.
func (c Config) StatusCategory(key string) string {
	for _, st := range c.Workflow.TaskStatuses {
		if st.Key == key {
			return st.Category
		}
	}
	return ""
}
