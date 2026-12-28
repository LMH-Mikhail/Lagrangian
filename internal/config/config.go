// Package config 管理 Lagrangian 的外部 YAML 配置文件（L3 配置与策略层）。
// 设计约束：默认值严格遵循中性、跨平台、零个人/组织假设原则；写入磁盘采用临时文件 + 原子重命名（0600 权限）。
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

// CurrentVersion 表示当前配置文件 Schema 版本号。
const CurrentVersion = 1

// Config 是 lagrangian-server 的顶层运行时配置结构，覆盖服务监听、存储路径、
// 工作流状态机、Git 策略、可插拔组件槽位、星轨布局以及自动归类与摘要策略。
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
	Retention            RetentionConfig            `yaml:"retention,omitempty" json:"retention"`
}

// RetentionConfig 定义平台数据保留周期与自动清理策略（L3 配置层）。
// 安全约定：所有天数字段值为 0 表示永不自动删除；默认仅开启低价值过程数据与已通过/已取消 Worktree 的回收，
// 失败现场、报告快照、执行主记录与未关联对话默认 0（永久保留），任务台账与知识库等核心资产硬编码排除永不自动删除。
type RetentionConfig struct {
	Enabled                  bool   `yaml:"enabled" json:"enabled"`
	CronExpr                 string `yaml:"cron_expr" json:"cron_expr"`
	OutboxMessagesDays       int    `yaml:"outbox_messages_days" json:"outbox_messages_days"`
	BotPendingActionsDays    int    `yaml:"bot_pending_actions_days" json:"bot_pending_actions_days"`
	BranchActionJobsDays     int    `yaml:"branch_action_jobs_days" json:"branch_action_jobs_days"`
	AutoRunEventsDays        int    `yaml:"auto_run_events_days" json:"auto_run_events_days"`
	SucceededWorktreeDays    int    `yaml:"succeeded_worktree_days" json:"succeeded_worktree_days"`
	RunArtifactsDays         int    `yaml:"run_artifacts_days" json:"run_artifacts_days"`
	FailedWorktreeDays       int    `yaml:"failed_worktree_days" json:"failed_worktree_days"`
	AutoRunsDays             int    `yaml:"auto_runs_days" json:"auto_runs_days"`
	ExternalRunsDays         int    `yaml:"external_runs_days" json:"external_runs_days"`
	ReportSnapshotsDays      int    `yaml:"report_snapshots_days" json:"report_snapshots_days"`
	UnlinkedAgentThreadsDays int    `yaml:"unlinked_agent_threads_days" json:"unlinked_agent_threads_days"`
	ToolchainCacheMaxGB      int    `yaml:"toolchain_cache_max_gb" json:"toolchain_cache_max_gb"`
	TempRuntimeCacheDays     int    `yaml:"temp_runtime_cache_days" json:"temp_runtime_cache_days"`
}

// DefaultRetentionConfig 返回安全优先的默认保留配置：默认清理过程数据与终态临时现场，历史资产全部永久保留（0）。
func DefaultRetentionConfig() RetentionConfig {
	return RetentionConfig{
		Enabled:                  true,
		CronExpr:                 "30 3 * * *",
		OutboxMessagesDays:       30,
		BotPendingActionsDays:    7,
		BranchActionJobsDays:     14,
		AutoRunEventsDays:        30,
		SucceededWorktreeDays:    7,
		RunArtifactsDays:         30,
		FailedWorktreeDays:       0,
		AutoRunsDays:             0,
		ExternalRunsDays:         0,
		ReportSnapshotsDays:      0,
		UnlinkedAgentThreadsDays: 0,
		ToolchainCacheMaxGB:      0,
		TempRuntimeCacheDays:     0,
	}
}

func clampNonNegativeDays(v *int) {
	if *v < 0 {
		*v = 0
	}
	if *v > 3650 {
		*v = 3650
	}
}

func (r *RetentionConfig) normalize() {
	r.CronExpr = strings.TrimSpace(r.CronExpr)
	if r.CronExpr == "" {
		r.CronExpr = "30 3 * * *"
	}
	clampNonNegativeDays(&r.OutboxMessagesDays)
	clampNonNegativeDays(&r.BotPendingActionsDays)
	clampNonNegativeDays(&r.BranchActionJobsDays)
	clampNonNegativeDays(&r.AutoRunEventsDays)
	clampNonNegativeDays(&r.SucceededWorktreeDays)
	clampNonNegativeDays(&r.RunArtifactsDays)
	clampNonNegativeDays(&r.FailedWorktreeDays)
	clampNonNegativeDays(&r.AutoRunsDays)
	clampNonNegativeDays(&r.ExternalRunsDays)
	clampNonNegativeDays(&r.ReportSnapshotsDays)
	clampNonNegativeDays(&r.UnlinkedAgentThreadsDays)
	if r.ToolchainCacheMaxGB < 0 {
		r.ToolchainCacheMaxGB = 0
	}
	if r.ToolchainCacheMaxGB > 500 {
		r.ToolchainCacheMaxGB = 500
	}
	clampNonNegativeDays(&r.TempRuntimeCacheDays)
}

// WorkflowTemplateSyncConfig 控制从指定知识库目录单向同步已核验工作流模板的 L3 策略。
type WorkflowTemplateSyncConfig struct {
	Enabled               bool   `yaml:"enabled" json:"enabled"`
	KnowledgeBaseID       string `yaml:"knowledge_base_id,omitempty" json:"knowledge_base_id,omitempty"`
	PathPrefix            string `yaml:"path_prefix,omitempty" json:"path_prefix,omitempty"`
	RequireVerifiedStatus bool   `yaml:"require_verified_status" json:"require_verified_status"`
	HideBuiltinTemplates  bool   `yaml:"hide_builtin_templates" json:"hide_builtin_templates"`
}

// DefaultWorkflowTemplateSyncConfig 返回默认关闭的中性知识库模板同步配置。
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

// AutoTriageConfig 控制零手工活动归类、子任务同步与防抖实时快照维护的 L3 用户策略。
type AutoTriageConfig struct {
	Enabled                   bool   `yaml:"enabled" json:"enabled"`
	DebounceMinutes           int    `yaml:"debounce_minutes" json:"debounce_minutes"`
	AutoCreateDeliverableTask bool   `yaml:"auto_create_deliverable_task" json:"auto_create_deliverable_task"`
	NewTaskPolicy             string `yaml:"new_task_policy,omitempty" json:"new_task_policy,omitempty"` // "notify_confirm" | "auto" | "off"
	SupportBucketEnabled      bool   `yaml:"support_bucket_enabled" json:"support_bucket_enabled"`
	SupportBucketTaskID       string `yaml:"support_bucket_task_id,omitempty" json:"support_bucket_task_id,omitempty"`
	SupportBucketTitle        string `yaml:"support_bucket_title,omitempty" json:"support_bucket_title,omitempty"`
	AutoIgnoreNoise           bool   `yaml:"auto_ignore_noise" json:"auto_ignore_noise"`
	AutoUpdateTaskStatus      bool   `yaml:"auto_update_task_status" json:"auto_update_task_status"`
	LLMRoute                  string `yaml:"llm_route,omitempty" json:"llm_route,omitempty"`
}

// DefaultAutoTriageConfig 返回中性的默认活动归类与防抖刷新策略（新事项默认走机器人通知确认，不直接自动建任务）。
func DefaultAutoTriageConfig() AutoTriageConfig {
	return AutoTriageConfig{
		Enabled:                   true,
		DebounceMinutes:           15,
		AutoCreateDeliverableTask: false,
		NewTaskPolicy:             "notify_confirm",
		SupportBucketEnabled:      true,
		SupportBucketTitle:        "Support & Triage",
		AutoIgnoreNoise:           true,
		AutoUpdateTaskStatus:      true,
		LLMRoute:                  "digest",
	}
}

// EffectiveNewTaskPolicy 返回归一化后的新事项建任务策略："notify_confirm"（默认）、"auto" 或 "off"。
func (a AutoTriageConfig) EffectiveNewTaskPolicy() string {
	switch strings.ToLower(strings.TrimSpace(a.NewTaskPolicy)) {
	case "auto":
		return "auto"
	case "off":
		return "off"
	case "notify_confirm":
		return "notify_confirm"
	default:
		if a.AutoCreateDeliverableTask {
			return "auto"
		}
		return "notify_confirm"
	}
}

func (a *AutoTriageConfig) normalize() {
	if a.DebounceMinutes <= 0 {
		a.DebounceMinutes = 15
	}
	if a.DebounceMinutes > 1440 {
		a.DebounceMinutes = 1440
	}
	switch strings.ToLower(strings.TrimSpace(a.NewTaskPolicy)) {
	case "auto":
		a.NewTaskPolicy = "auto"
		a.AutoCreateDeliverableTask = true
	case "off":
		a.NewTaskPolicy = "off"
		a.AutoCreateDeliverableTask = false
	case "notify_confirm":
		a.NewTaskPolicy = "notify_confirm"
		a.AutoCreateDeliverableTask = false
	default:
		a.NewTaskPolicy = "notify_confirm"
		a.AutoCreateDeliverableTask = false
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

// ProgressDigestConfig 控制任务日间规则草稿滚动与定时 AI 进展提炼策略。
type ProgressDigestConfig struct {
	Enabled        bool     `yaml:"enabled" json:"enabled"`
	AutoDraft      bool     `yaml:"auto_draft" json:"auto_draft"`                 // roll rule-based daytime draft on new activity
	DailyTime      string   `yaml:"daily_time,omitempty" json:"daily_time"`       // legacy single "HH:MM", kept in sync with daily_times[0]
	DailyTimes     []string `yaml:"daily_times,omitempty" json:"daily_times"`     // one or more local "HH:MM" times, e.g. ["12:00", "18:30"]
	OnStatusChange bool     `yaml:"on_status_change" json:"on_status_change"`     // auto-trigger AI digest on task status change
	Template       string   `yaml:"template,omitempty" json:"template,omitempty"` // optional custom Markdown outline/instructions
}

// DefaultProgressDigestConfig 返回默认开启日间草稿与 18:30 提炼的进展摘要配置。
func DefaultProgressDigestConfig() ProgressDigestConfig {
	return ProgressDigestConfig{
		Enabled:        true,
		AutoDraft:      true,
		DailyTime:      "18:30",
		OnStatusChange: true,
	}
}

// EffectiveDailyTimes 返回去重并按字典序排序的本地 "HH:MM" 定时提炼时刻列表。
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

// MatchesTime 判断给定本地时刻 hhmm（"HH:MM"）是否命中任意已配置的每日提炼时刻。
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

// OrbitSectorConfig 控制星轨视图中单个扇区的环层数、每环容量、排序及节点手动钉选环位。
type OrbitSectorConfig struct {
	RingCount      int            `yaml:"ring_count" json:"ring_count"`
	RingCapacities []int          `yaml:"ring_capacities" json:"ring_capacities"`
	SortOrder      string         `yaml:"sort_order" json:"sort_order"` // "newest_first" | "oldest_first"
	NodeRings      map[string]int `yaml:"node_rings,omitempty" json:"node_rings,omitempty"`
}

// OrbitConfig 存储星轨视图全部 5 个扇区的用户可定制环层布局配置。
type OrbitConfig struct {
	Sectors map[string]OrbitSectorConfig `yaml:"sectors,omitempty" json:"sectors"`
}

// OrbitSectorKeys 定义星轨视图支持的 5 个固定扇区标识。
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

// DefaultOrbitSectorConfig 返回单个扇区的默认双环布局配置。
func DefaultOrbitSectorConfig() OrbitSectorConfig {
	return OrbitSectorConfig{
		RingCount:      2,
		RingCapacities: defaultOrbitRingCapacities(2),
		SortOrder:      "newest_first",
		NodeRings:      map[string]int{},
	}
}

// DefaultOrbitConfig 返回包含全部 5 个扇区默认布局的星轨配置。
func DefaultOrbitConfig() OrbitConfig {
	sectors := make(map[string]OrbitSectorConfig, len(OrbitSectorKeys))
	for _, k := range OrbitSectorKeys {
		sectors[k] = DefaultOrbitSectorConfig()
	}
	return OrbitConfig{Sectors: sectors}
}

// ServerConfig 控制 HTTP 服务的运行模式、监听地址/端口以及 Bearer Token 鉴权开关。
// 安全约定：standalone 默认仅监听 127.0.0.1；server 模式默认监听 0.0.0.0 且应配合 AuthEnabled 使用。
type ServerConfig struct {
	Mode        string `yaml:"mode" json:"mode"`                     // "standalone" | "server"
	Host        string `yaml:"host,omitempty" json:"host,omitempty"` // Optional override; empty derives from mode
	Port        int    `yaml:"port" json:"port"`
	AuthEnabled bool   `yaml:"auth_enabled" json:"auth_enabled"`
	APITokenRef string `yaml:"api_token_ref" json:"api_token_ref"`
}

// EffectiveHost 返回实际监听地址：显式配置 Host 时优先使用，否则按 Mode 推导（server→0.0.0.0，standalone→127.0.0.1）。
func (s ServerConfig) EffectiveHost() string {
	if h := strings.TrimSpace(s.Host); h != "" {
		return h
	}
	if s.Mode == "server" {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

// StorageConfig 定义本地数据根目录、SQLite 数据库路径与附件存储目录。
type StorageConfig struct {
	DataDir        string `yaml:"data_dir" json:"data_dir"`
	DBPath         string `yaml:"db_path" json:"db_path"`
	AttachmentsDir string `yaml:"attachments_dir" json:"attachments_dir"`
}

// StatusSpec 描述单个自定义任务状态及其归属的通用分类（todo/active/blocked/paused/done）。
type StatusSpec struct {
	Key      string `yaml:"key" json:"key"`
	Label    string `yaml:"label" json:"label"`
	Category string `yaml:"category" json:"category"` // "todo" | "active" | "blocked" | "paused" | "done"
	Color    string `yaml:"color" json:"color"`
}

// WorkflowConfig 定义工作台可定制的任务状态流。
type WorkflowConfig struct {
	TaskStatuses []StatusSpec `yaml:"task_statuses" json:"task_statuses"`
}

// GitConfig 配置提交作者别名匹配、Rebase 自动对账开关以及基线主分支识别模式。
type GitConfig struct {
	AuthorAliases       []string `yaml:"author_aliases" json:"author_aliases"`
	AutoReconcileRebase bool     `yaml:"auto_reconcile_rebase" json:"auto_reconcile_rebase"`
	BaseBranchPatterns  []string `yaml:"base_branch_patterns,omitempty" json:"base_branch_patterns,omitempty"`
}

// ComponentSlot 是可插拔组件的通用声明式配置槽位（凭据仅记录 SecretRef 引用）。
type ComponentSlot struct {
	ID        string            `yaml:"id" json:"id"`
	Name      string            `yaml:"name" json:"name"`
	Driver    string            `yaml:"driver" json:"driver"`
	Enabled   bool              `yaml:"enabled" json:"enabled"`
	SecretRef string            `yaml:"secret_ref,omitempty" json:"secret_ref,omitempty"`
	Options   map[string]string `yaml:"options,omitempty" json:"options,omitempty"`
}

// MCPConfig 控制内置 MCP Server 网关的启用状态、传输协议与写操作授权边界。
type MCPConfig struct {
	Enabled    bool   `yaml:"enabled" json:"enabled"`
	Transport  string `yaml:"transport" json:"transport"` // "stdio" | "http_sse"
	AllowWrite bool   `yaml:"allow_write" json:"allow_write"`
}

// RunnerConfig 控制 7x24 自主执行引擎的并发度、允许执行窗口、Worktree 根目录及人工决策免打扰窗口。
// 注意：EnableAutoPickup 为隐藏内部门控，默认 false，不得在前端 UI 中暴露。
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

// ComponentsConfig 聚合平台全部可插拔组件槽位及 MCP、Runner 子系统配置。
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

// Default 生成零个人数据、跨平台可移植的默认基线配置。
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
		Retention:            DefaultRetentionConfig(),
	}
}

// DefaultStatuses 返回平台内置的 8 态中性任务状态流（含静默搁置态 paused）。
func DefaultStatuses() []StatusSpec {
	return []StatusSpec{
		{Key: "backlog", Label: "待规划", Category: "todo", Color: "#8b949e"},
		{Key: "ready", Label: "就绪", Category: "todo", Color: "#58a6ff"},
		{Key: "in_progress", Label: "进行中", Category: "active", Color: "#3fb950"},
		{Key: "blocked", Label: "阻塞中", Category: "blocked", Color: "#f85149"},
		{Key: "paused", Label: "已搁置", Category: "paused", Color: "#94a3b8"},
		{Key: "in_review", Label: "待验收", Category: "active", Color: "#d29922"},
		{Key: "done", Label: "已完成", Category: "done", Color: "#a371f7"},
		{Key: "canceled", Label: "已取消", Category: "done", Color: "#6e7681"},
	}
}

// Load 从 filePath 读取 YAML 配置，并依据 layout 补全缺省字段与执行合法性校验。
// 文件不存在时返回 (Default(layout), false, nil)，不视为错误。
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

// Save 校验并规范化配置后，通过 0600 临时文件 + os.Rename 原子写入 filePath，防止半写损坏。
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

// Normalize 填充缺失默认值、避免 nil 切片导致 JSON 序列化为 null，并对星轨与定时配置做边界收敛。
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
	} else {
		c.ensurePausedStatus()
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
	c.Retention.normalize()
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

// Validate 校验运行模式、端口范围、任务状态键唯一性以及每日摘要时刻格式（HH:MM）。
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

// HasStatus 判断指定状态键是否存在于当前工作流配置中。
func (c Config) HasStatus(key string) bool {
	for _, st := range c.Workflow.TaskStatuses {
		if st.Key == key {
			return true
		}
	}
	return false
}

// ensurePausedStatus 为存量配置文件平滑补齐默认搁置状态（category="paused"），
// 若用户已配置任意 paused 类别状态或已存在 key="paused" 则保持原样不覆盖。
func (c *Config) ensurePausedStatus() {
	for _, st := range c.Workflow.TaskStatuses {
		if strings.TrimSpace(st.Category) == "paused" || strings.TrimSpace(st.Key) == "paused" {
			return
		}
	}
	pausedSpec := StatusSpec{Key: "paused", Label: "已搁置", Category: "paused", Color: "#94a3b8"}
	insertAt := len(c.Workflow.TaskStatuses)
	for i, st := range c.Workflow.TaskStatuses {
		if strings.TrimSpace(st.Category) == "blocked" {
			insertAt = i + 1
		}
	}
	if insertAt == len(c.Workflow.TaskStatuses) {
		for i, st := range c.Workflow.TaskStatuses {
			if strings.TrimSpace(st.Category) == "done" {
				insertAt = i
				break
			}
		}
	}
	updated := make([]StatusSpec, 0, len(c.Workflow.TaskStatuses)+1)
	updated = append(updated, c.Workflow.TaskStatuses[:insertAt]...)
	updated = append(updated, pausedSpec)
	updated = append(updated, c.Workflow.TaskStatuses[insertAt:]...)
	c.Workflow.TaskStatuses = updated
}

// StatusCategory 返回状态键对应的通用状态分类（"todo"|"active"|"blocked"|"paused"|"done"），未找到返回空串。
func (c Config) StatusCategory(key string) string {
	for _, st := range c.Workflow.TaskStatuses {
		if st.Key == key {
			return st.Category
		}
	}
	return ""
}

// IsPausedStatus 判断指定状态键是否归属于静默搁置分类（category == "paused"）。
func (c Config) IsPausedStatus(key string) bool {
	return c.StatusCategory(key) == "paused"
}
