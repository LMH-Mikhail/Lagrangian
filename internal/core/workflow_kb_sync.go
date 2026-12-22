// 本文件实现以知识库 Markdown（YAML Frontmatter + 正文）为单向真源的工作流模板解析、
// 单向同步、失效裁剪以及按核验状态与目标入口筛选模板列表的能力。
// 关键不变量：知识库来源模板入库一律只读（ReadOnly=true）；声明 guardrails.read_only 时
// 强制收紧 workspace_mode="readonly" 且 diff 配额清零；与内置模板同 ID 时自动加 "kb-" 前缀避让。
package core

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/components/knowledge"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"gopkg.in/yaml.v3"
)

// KBWorkflowTemplateSyncResult 汇总单次知识库工作流模板单向同步的扫描、增删改及核验态统计。
type KBWorkflowTemplateSyncResult struct {
	KnowledgeBaseID   string   `json:"knowledge_base_id"`
	KnowledgeBaseName string   `json:"knowledge_base_name,omitempty"`
	PathPrefix        string   `json:"path_prefix"`
	CommitSHA         string   `json:"commit_sha,omitempty"`
	Scanned           int      `json:"scanned"`
	Created           int      `json:"created"`
	Updated           int      `json:"updated"`
	Removed           int      `json:"removed"`
	VerifiedCount     int      `json:"verified_count"`
	DraftCount        int      `json:"draft_count"`
	DeprecatedCount   int      `json:"deprecated_count"`
	Errors            []string `json:"errors,omitempty"`
}

type kbTemplateRunnerDefaults struct {
	WorkspaceMode     string                `yaml:"workspace_mode"`
	StepExecutionMode string                `yaml:"step_execution_mode"`
	Stages            []string              `yaml:"stages"`
	Steps             []domain.WorkflowStep `yaml:"steps"`
	Edges             []domain.WorkflowEdge `yaml:"edges"`
	AllowedPaths      []string              `yaml:"allowed_paths"`
	ForbiddenPaths    []string              `yaml:"forbidden_paths"`
	MaxDiffFiles      *int                  `yaml:"max_diff_files"`
	MaxDiffLines      *int                  `yaml:"max_diff_lines"`
	VerifyCommands    []string              `yaml:"verify_commands"`
	ReproduceCommand  string                `yaml:"reproduce_command"`
	MaxFixRounds      *int                  `yaml:"max_fix_rounds"`
	TimeoutSec        *int                  `yaml:"timeout_sec"`
	DeliveryPolicy    string                `yaml:"delivery_policy"`
}

type kbWorkflowTemplateFrontmatter struct {
	ID                 string                               `yaml:"id"`
	Name               string                               `yaml:"name"`
	Title              string                               `yaml:"title"`
	Description        string                               `yaml:"description"`
	Status             string                               `yaml:"status"`
	VerificationStatus string                               `yaml:"verification_status"`
	VerifiedAt         string                               `yaml:"verified_at"`
	Version            string                               `yaml:"version"`
	Targets            []string                             `yaml:"targets"`
	TitleTemplate      string                               `yaml:"title_template"`
	Inputs             []domain.WorkflowInputField          `yaml:"inputs"`
	PreflightChecks    []domain.WorkflowPreflightCheck      `yaml:"preflight_checks"`
	Guardrails         domain.WorkflowGuardrails            `yaml:"guardrails"`
	OutputContract       domain.WorkflowOutputContract        `yaml:"output_contract"`
	OrchestratorDefaults *domain.WorkflowOrchestratorDefaults `yaml:"orchestrator_defaults"`
	MulticaDefaults      *domain.WorkflowOrchestratorDefaults `yaml:"multica_defaults"`
	RunnerDefaults       *kbTemplateRunnerDefaults            `yaml:"runner_defaults"`
	// Optional top-level aliases for runner fields
	WorkspaceMode  string   `yaml:"workspace_mode"`
	DeliveryPolicy string   `yaml:"delivery_policy"`
	TimeoutSec     *int     `yaml:"timeout_sec"`
	AllowedPaths   []string `yaml:"allowed_paths"`
	ForbiddenPaths []string `yaml:"forbidden_paths"`
	VerifyCommands []string `yaml:"verify_commands"`
}

// ParseKBWorkflowTemplateMarkdown 解析知识库中带 YAML Frontmatter 的工作流模板 Markdown 文件，
// 归一化入参 schema、前置检查、执行护栏、输出契约与 Runner 默认值，生成只读 WorkflowTemplate 模型。
func ParseKBWorkflowTemplateMarkdown(kbID, relPath, commitSHA, raw string) (domain.WorkflowTemplate, error) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.TrimPrefix(norm, "\ufeff")
	trimmed := strings.TrimSpace(norm)
	if !strings.HasPrefix(trimmed, "---\n") {
		return domain.WorkflowTemplate{}, fmt.Errorf("%s: 缺少 YAML Frontmatter 头部（必须以 --- 开头）", relPath)
	}
	rest := trimmed[len("---\n"):]
	endIdx := strings.Index(rest, "\n---\n")
	endLen := len("\n---\n")
	if endIdx < 0 {
		if strings.HasSuffix(rest, "\n---") {
			endIdx = len(rest) - len("\n---")
			endLen = len("\n---")
		} else {
			return domain.WorkflowTemplate{}, fmt.Errorf("%s: YAML Frontmatter 未闭合（缺少结束 ---）", relPath)
		}
	}
	fmRaw := rest[:endIdx]
	body := strings.TrimSpace(rest[endIdx+endLen:])

	var fm kbWorkflowTemplateFrontmatter
	if err := yaml.Unmarshal([]byte(fmRaw), &fm); err != nil {
		return domain.WorkflowTemplate{}, fmt.Errorf("%s: YAML Frontmatter 解析失败: %w", relPath, err)
	}

	id := sanitizeTemplateSlug(fm.ID)
	if id == "" {
		base := strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath))
		id = sanitizeTemplateSlug(base)
	}
	if id == "" {
		return domain.WorkflowTemplate{}, fmt.Errorf("%s: 无法生成模板 ID", relPath)
	}
	// Namespace KB templates cleanly only if colliding with known builtin IDs without explicit prefix.
	name := strings.TrimSpace(fm.Name)
	if name == "" {
		name = strings.TrimSpace(fm.Title)
	}
	if name == "" {
		name = id
	}
	if body == "" {
		return domain.WorkflowTemplate{}, fmt.Errorf("%s: 模板正文不能为空", relPath)
	}

	verStatus := normalizeVerificationStatus(nonEmpty(fm.VerificationStatus, fm.Status))
	targets := normalizeWorkflowTargets(fm.Targets)
	inputs, err := normalizeWorkflowInputs(fm.Inputs)
	if err != nil {
		return domain.WorkflowTemplate{}, fmt.Errorf("%s: %w", relPath, err)
	}
	checks := normalizePreflightChecks(fm.PreflightChecks)
	guardrails := fm.Guardrails
	guardrails.ConcurrencyLock = strings.TrimSpace(guardrails.ConcurrencyLock)
	guardrails.ForbiddenActions = cleanStrings(guardrails.ForbiddenActions)

	outContract := fm.OutputContract
	outContract.SummaryFormat = strings.TrimSpace(outContract.SummaryFormat)
	outContract.RequiredSections = cleanStrings(outContract.RequiredSections)
	outContract.WritebackRules = strings.TrimSpace(outContract.WritebackRules)

	var orchDefs *domain.WorkflowOrchestratorDefaults
	rawOrchDefs := fm.OrchestratorDefaults
	if rawOrchDefs == nil {
		rawOrchDefs = fm.MulticaDefaults
	}
	if rawOrchDefs != nil {
		od := *rawOrchDefs
		od.Workspace = strings.TrimSpace(od.Workspace)
		od.Agent = strings.TrimSpace(od.Agent)
		od.Project = strings.TrimSpace(od.Project)
		od.Priority = strings.TrimSpace(od.Priority)
		od.Status = strings.TrimSpace(od.Status)
		od.TitleTemplate = strings.TrimSpace(od.TitleTemplate)
		orchDefs = &od
	}

	titleTpl := strings.TrimSpace(fm.TitleTemplate)
	if titleTpl == "" && orchDefs != nil {
		titleTpl = orchDefs.TitleTemplate
	}

	spec := &domain.WorkflowTemplateContractSpec{
		Targets:              targets,
		TitleTemplate:        titleTpl,
		Inputs:               inputs,
		PreflightChecks:      checks,
		Guardrails:           guardrails,
		OutputContract:       outContract,
		OrchestratorDefaults: orchDefs,
	}

	wsMode := "readonly"
	stepExecMode := "single_session"
	stages := []string{"context_gather", "execute", "deliver"}
	var steps []domain.WorkflowStep
	var edges []domain.WorkflowEdge
	allowedPaths := cleanStrings(fm.AllowedPaths)
	forbiddenPaths := cleanStrings(fm.ForbiddenPaths)
	verifyCmds := cleanStrings(fm.VerifyCommands)
	reproduceCmd := ""
	maxDiffFiles := 25
	maxDiffLines := 1200
	maxFixRounds := 2
	timeoutSec := 1800
	deliveryPolicy := "local_branch_only"

	if strings.TrimSpace(fm.WorkspaceMode) != "" {
		wsMode = normalizeWorkspaceMode(fm.WorkspaceMode)
	} else if !guardrails.ReadOnly {
		wsMode = "readonly"
	}
	if strings.TrimSpace(fm.DeliveryPolicy) != "" {
		deliveryPolicy = normalizeDeliveryPolicy(fm.DeliveryPolicy)
	}
	if fm.TimeoutSec != nil && *fm.TimeoutSec > 0 {
		timeoutSec = *fm.TimeoutSec
	}

	if rd := fm.RunnerDefaults; rd != nil {
		if strings.TrimSpace(rd.WorkspaceMode) != "" {
			wsMode = normalizeWorkspaceMode(rd.WorkspaceMode)
		}
		if strings.TrimSpace(rd.StepExecutionMode) != "" {
			stepExecMode = normalizeStepExecutionMode(rd.StepExecutionMode)
		}
		if len(rd.Stages) > 0 {
			stages = normalizeStages(rd.Stages)
		}
		if len(rd.Steps) > 0 {
			cleanedSteps, serr := normalizeWorkflowSteps(rd.Steps)
			if serr != nil {
				return domain.WorkflowTemplate{}, fmt.Errorf("%s: runner_defaults.steps 无效: %w", relPath, serr)
			}
			steps = cleanedSteps
			edges = normalizeWorkflowEdges(steps, rd.Edges)
		}
		if len(rd.AllowedPaths) > 0 {
			allowedPaths = cleanStrings(rd.AllowedPaths)
		}
		if len(rd.ForbiddenPaths) > 0 {
			forbiddenPaths = cleanStrings(rd.ForbiddenPaths)
		}
		if len(rd.VerifyCommands) > 0 {
			verifyCmds = cleanStrings(rd.VerifyCommands)
		}
		if strings.TrimSpace(rd.ReproduceCommand) != "" {
			reproduceCmd = strings.TrimSpace(rd.ReproduceCommand)
		}
		if rd.MaxDiffFiles != nil && *rd.MaxDiffFiles >= 0 {
			maxDiffFiles = *rd.MaxDiffFiles
		}
		if rd.MaxDiffLines != nil && *rd.MaxDiffLines >= 0 {
			maxDiffLines = *rd.MaxDiffLines
		}
		if rd.MaxFixRounds != nil && *rd.MaxFixRounds >= 0 {
			maxFixRounds = *rd.MaxFixRounds
		}
		if rd.TimeoutSec != nil && *rd.TimeoutSec > 0 {
			timeoutSec = *rd.TimeoutSec
		}
		if strings.TrimSpace(rd.DeliveryPolicy) != "" {
			deliveryPolicy = normalizeDeliveryPolicy(rd.DeliveryPolicy)
		}
	}

	// 模板护栏声明只读红线时，强制收紧运行模式为 readonly 并把文件/行变更上限归零，防止 runner_defaults 绕过。
	if guardrails.ReadOnly {
		wsMode = "readonly"
		maxDiffFiles = 0
		maxDiffLines = 0
	}

	tpl := domain.WorkflowTemplate{
		ID:                 id,
		Name:               name,
		Description:        strings.TrimSpace(fm.Description),
		Builtin:            false,
		SourceKind:         "knowledge_base",
		SourceKBID:         strings.TrimSpace(kbID),
		SourceRelPath:      filepath.ToSlash(strings.TrimLeft(relPath, "/")),
		SourceCommitSHA:    strings.TrimSpace(commitSHA),
		ReadOnly:           true,
		VerificationStatus: verStatus,
		VerifiedAt:         strings.TrimSpace(fm.VerifiedAt),
		TemplateVersion:    strings.TrimSpace(fm.Version),
		ContractSpec:       spec,
		WorkspaceMode:      wsMode,
		Stages:             stages,
		Steps:              steps,
		Edges:              edges,
		StepExecutionMode:  stepExecMode,
		PromptTemplate:     body,
		AllowedPaths:       allowedPaths,
		ForbiddenPaths:     forbiddenPaths,
		MaxDiffFiles:       maxDiffFiles,
		MaxDiffLines:       maxDiffLines,
		VerifyCommands:     verifyCmds,
		ReproduceCommand:   reproduceCmd,
		MaxFixRounds:       maxFixRounds,
		TimeoutSec:         timeoutSec,
		DeliveryPolicy:     deliveryPolicy,
		Enabled:            verStatus != "deprecated",
	}
	return tpl, nil
}

func sanitizeTemplateSlug(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	var b strings.Builder
	prevDash := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-_")
}

func normalizeVerificationStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "verified", "approved", "current":
		return "verified"
	case "deprecated", "archived":
		return "deprecated"
	default:
		return "draft"
	}
}

func normalizeWorkflowTarget(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "agent_direct":
		return "agent_direct"
	case "orchestrator", "external_orchestrator", "multica":
		return "orchestrator"
	case "lagrangian_runner":
		return "lagrangian_runner"
	default:
		return ""
	}
}

func normalizeWorkflowTargets(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		t := normalizeWorkflowTarget(raw)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	if len(out) == 0 {
		return []string{"agent_direct", "orchestrator", "lagrangian_runner"}
	}
	return out
}

func normalizeWorkflowInputs(in []domain.WorkflowInputField) ([]domain.WorkflowInputField, error) {
	seen := map[string]bool{}
	out := make([]domain.WorkflowInputField, 0, len(in))
	for _, f := range in {
		f.Name = strings.TrimSpace(f.Name)
		if f.Name == "" {
			return nil, fmt.Errorf("inputs 中存在空字段名")
		}
		if seen[f.Name] {
			return nil, fmt.Errorf("inputs 中存在重复字段名 %q", f.Name)
		}
		seen[f.Name] = true
		f.Label = strings.TrimSpace(f.Label)
		if f.Label == "" {
			f.Label = f.Name
		}
		f.Type = strings.ToLower(strings.TrimSpace(f.Type))
		switch f.Type {
		case "", "string", "text":
			f.Type = "string"
		case "number", "int", "integer", "float":
			f.Type = "number"
		case "boolean", "bool":
			f.Type = "boolean"
		case "enum", "select":
			f.Type = "enum"
		case "string_list", "list", "array":
			f.Type = "string_list"
		default:
			return nil, fmt.Errorf("输入字段 %q 的类型 %q 不受支持", f.Name, f.Type)
		}
		f.Options = cleanStrings(f.Options)
		if f.Type == "enum" && len(f.Options) == 0 {
			return nil, fmt.Errorf("枚举字段 %q 必须声明非空 options", f.Name)
		}
		f.Pattern = strings.TrimSpace(f.Pattern)
		f.Placeholder = strings.TrimSpace(f.Placeholder)
		f.Description = strings.TrimSpace(f.Description)
		out = append(out, f)
	}
	return out, nil
}

func normalizePreflightChecks(in []domain.WorkflowPreflightCheck) []domain.WorkflowPreflightCheck {
	out := make([]domain.WorkflowPreflightCheck, 0, len(in))
	for idx, c := range in {
		c.ID = strings.TrimSpace(c.ID)
		c.Title = strings.TrimSpace(c.Title)
		c.Check = strings.TrimSpace(c.Check)
		if c.Title == "" && c.Check == "" {
			continue
		}
		if c.ID == "" {
			c.ID = fmt.Sprintf("check-%d", idx+1)
		}
		if c.Title == "" {
			c.Title = c.ID
		}
		switch strings.ToLower(strings.TrimSpace(c.OnFail)) {
		case "abort":
			c.OnFail = "abort"
		default:
			c.OnFail = "block_and_report"
		}
		out = append(out, c)
	}
	return out
}

// SyncWorkflowTemplatesFromKB 从配置的知识库与路径前缀单向同步工作流模板到数据库：
// 跳过 README/index 及以下划线或点开头的文件/目录，解析失败仅记录单文件错误不中断整体同步，
// 同步结束后按 keepIDs 裁剪已从知识库移除的失效模板。syncKBFirst=true 时会先拉取知识库远端更新。
func (s *Service) SyncWorkflowTemplatesFromKB(ctx context.Context, syncKBFirst bool) (KBWorkflowTemplateSyncResult, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return KBWorkflowTemplateSyncResult{}, err
	}
	wcfg := cfg.WorkflowTemplateSync
	if strings.TrimSpace(wcfg.KnowledgeBaseID) == "" {
		return KBWorkflowTemplateSyncResult{}, fmt.Errorf("%w: 未配置模板来源知识库 (workflow_template_sync.knowledge_base_id)", ErrValidation)
	}

	var kb domain.KnowledgeBase
	if syncKBFirst {
		kb, err = s.SyncKnowledgeBase(ctx, wcfg.KnowledgeBaseID)
		if err != nil {
			return KBWorkflowTemplateSyncResult{}, err
		}
	} else {
		kb, err = store.GetKnowledgeBase(ctx, wcfg.KnowledgeBaseID)
		if err != nil {
			return KBWorkflowTemplateSyncResult{}, err
		}
	}

	prefix := strings.TrimLeft(filepath.ToSlash(strings.TrimSpace(wcfg.PathPrefix)), "/")
	if prefix == "" {
		prefix = "Workflows/"
	} else if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	res := KBWorkflowTemplateSyncResult{
		KnowledgeBaseID:   kb.ID,
		KnowledgeBaseName: kb.Name,
		PathPrefix:        prefix,
		CommitSHA:         kb.LastCommitSHA,
	}

	rootDir := knowledge.RootDir(kb)
	targetDir := filepath.Join(rootDir, filepath.FromSlash(strings.TrimSuffix(prefix, "/")))
	info, statErr := os.Stat(targetDir)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			removed, _ := store.PruneKBWorkflowTemplates(ctx, kb.ID, map[string]bool{})
			res.Removed = removed
			res.Errors = append(res.Errors, fmt.Sprintf("目录 %s 尚不存在，已跳过同步", prefix))
			return res, nil
		}
		return res, statErr
	}
	if !info.IsDir() {
		return res, fmt.Errorf("%w: 路径 %s 不是目录", ErrValidation, prefix)
	}

	var relFiles []string
	walkErr := filepath.WalkDir(targetDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if strings.HasPrefix(name, ".") || name == "assets" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".md") {
			return nil
		}
		if lower == "readme.md" || lower == "index.md" || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
			return nil
		}
		rel, rerr := filepath.Rel(rootDir, p)
		if rerr != nil {
			return nil
		}
		relFiles = append(relFiles, filepath.ToSlash(rel))
		return nil
	})
	if walkErr != nil {
		return res, walkErr
	}
	sort.Strings(relFiles)
	res.Scanned = len(relFiles)

	keepIDs := map[string]bool{}
	for _, rel := range relFiles {
		rawBytes, rerr := os.ReadFile(filepath.Join(rootDir, filepath.FromSlash(rel)))
		if rerr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: 读取失败: %v", rel, rerr))
			continue
		}
		tpl, perr := ParseKBWorkflowTemplateMarkdown(kb.ID, rel, kb.LastCommitSHA, string(rawBytes))
		if perr != nil {
			res.Errors = append(res.Errors, perr.Error())
			continue
		}
		// 若知识库模板 ID 与平台内置模板冲突，自动加 "kb-" 命名空间前缀避免覆写或主键冲突。
		if isBuiltinTemplateID(tpl.ID) {
			tpl.ID = "kb-" + tpl.ID
		}
		upserted, created, uerr := store.UpsertKBWorkflowTemplate(ctx, tpl)
		if uerr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: 写入模板失败: %v", rel, uerr))
			continue
		}
		keepIDs[upserted.ID] = true
		if created {
			res.Created++
		} else {
			res.Updated++
		}
		switch upserted.VerificationStatus {
		case "verified":
			res.VerifiedCount++
		case "deprecated":
			res.DeprecatedCount++
		default:
			res.DraftCount++
		}
	}

	removed, perr := store.PruneKBWorkflowTemplates(ctx, kb.ID, keepIDs)
	if perr != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("清理失效模板失败: %v", perr))
	} else {
		res.Removed = removed
	}

	if len(res.Errors) > 0 {
		log.Printf("[workflow_kb_sync] kb=%s scanned=%d created=%d updated=%d removed=%d errors=%d",
			kb.ID, res.Scanned, res.Created, res.Updated, res.Removed, len(res.Errors))
	}
	return res, nil
}

func isBuiltinTemplateID(id string) bool {
	for _, b := range domain.BuiltinWorkflowTemplates() {
		if b.ID == id {
			return true
		}
	}
	return false
}

// WorkflowTemplateListOptions 控制工作流模板列表查询时的核验态、隐藏内置模板与目标入口过滤行为。
type WorkflowTemplateListOptions struct {
	IncludeUnverified bool
	IncludeHidden     bool
	Target            string // 可选："agent_direct" | "orchestrator" | "lagrangian_runner"（兼容旧别名 "multica"）
}

// ListWorkflowTemplatesWithOptions 按配置门控（HideBuiltinTemplates / RequireVerifiedStatus）
// 与调用方选项过滤并返回可用的工作流模板列表。
func (s *Service) ListWorkflowTemplatesWithOptions(ctx context.Context, opts WorkflowTemplateListOptions) ([]domain.WorkflowTemplate, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	all, err := store.ListWorkflowTemplates(ctx)
	if err != nil {
		return nil, err
	}
	wcfg := cfg.WorkflowTemplateSync
	target := strings.ToLower(strings.TrimSpace(opts.Target))

	out := make([]domain.WorkflowTemplate, 0, len(all))
	for _, tpl := range all {
		if !opts.IncludeHidden && wcfg.HideBuiltinTemplates && (tpl.Builtin || tpl.SourceKind == "builtin") {
			continue
		}
		if !opts.IncludeUnverified {
			if !tpl.Enabled {
				continue
			}
			if wcfg.RequireVerifiedStatus && tpl.SourceKind == "knowledge_base" && tpl.VerificationStatus != "verified" {
				continue
			}
			if tpl.VerificationStatus == "deprecated" {
				continue
			}
		}
		if target != "" && !templateSupportsTarget(tpl, target) {
			continue
		}
		out = append(out, tpl)
	}
	return out, nil
}

func templateSupportsTarget(tpl domain.WorkflowTemplate, target string) bool {
	normTarget := normalizeWorkflowTarget(target)
	if normTarget == "" {
		return false
	}
	if tpl.ContractSpec == nil || len(tpl.ContractSpec.Targets) == 0 {
		// Legacy manual/builtin templates default to lagrangian_runner & agent_direct.
		return normTarget == "lagrangian_runner" || normTarget == "agent_direct"
	}
	for _, t := range tpl.ContractSpec.Targets {
		if normalizeWorkflowTarget(t) == normTarget {
			return true
		}
	}
	return false
}
