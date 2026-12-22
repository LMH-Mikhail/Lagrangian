// 本文件实现工作流模板契约校验与确定性五段式执行规范渲染引擎，供 Agent 直执、外部编排平台、
// Lagrangian Runner 与前端实时预览共用同一套强校验与渲染契约。
// 关键不变量：未核验/已废弃模板（非预览模式）、不兼容执行入口、缺失必填参数或存在未解析 {{placeholder}}
// 均会阻断渲染并返回结构化 WorkflowValidationIssue 列表。
package core

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// WorkflowValidationIssue 描述工作流模板校验或渲染阶段发现的单条结构化字段错误。
type WorkflowValidationIssue struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// RenderWorkflowTemplateRequest 定义工作流模板校验与渲染的输入参数。
type RenderWorkflowTemplateRequest struct {
	TemplateID      string         `json:"template_id"`
	Target          string         `json:"target"` // "agent_direct" | "orchestrator" | "lagrangian_runner"（兼容旧别名 "multica"）
	Inputs          map[string]any `json:"inputs"`
	TitleOverride   string         `json:"title_override,omitempty"`
	AllowUnverified bool           `json:"allow_unverified,omitempty"` // 仅限 UI 预览场景放行未核验/草稿模板
}

var templatePlaceholderRe = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.-]+)\s*\}\}`)

// ValidateAndRenderWorkflowTemplate 对指定模板依次执行核验态门禁、目标入口兼容性校验、
// 类型化入参校验与转换（默认值回填/正则/枚举/列表解析）及全量占位符完备性检查，
// 全部通过后输出标准化的五段式 Markdown 执行规范与渲染后的步骤/互斥锁配置。
func (s *Service) ValidateAndRenderWorkflowTemplate(
	ctx context.Context,
	req RenderWorkflowTemplateRequest,
) (domain.RenderedWorkflowSpec, []WorkflowValidationIssue, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.RenderedWorkflowSpec{}, nil, err
	}
	tplID := strings.TrimSpace(req.TemplateID)
	if tplID == "" {
		return domain.RenderedWorkflowSpec{}, []WorkflowValidationIssue{{
			Field:   "template_id",
			Code:    "required",
			Message: "template_id 不能为空",
		}}, fmt.Errorf("%w: template_id 不能为空", ErrValidation)
	}
	tpl, err := store.GetWorkflowTemplate(ctx, tplID)
	if err != nil {
		return domain.RenderedWorkflowSpec{}, nil, err
	}

	var issues []WorkflowValidationIssue

	if cfg.WorkflowTemplateSync.RequireVerifiedStatus && !req.AllowUnverified {
		if tpl.SourceKind == "knowledge_base" && tpl.VerificationStatus != "verified" {
			issues = append(issues, WorkflowValidationIssue{
				Field:   "verification_status",
				Code:    "not_verified",
				Message: fmt.Sprintf("模板 %q 当前状态为 %q，尚未人工核验（需将 status 设为 verified 后同步生效）", tpl.ID, tpl.VerificationStatus),
			})
		}
	}
	if tpl.VerificationStatus == "deprecated" && !req.AllowUnverified {
		issues = append(issues, WorkflowValidationIssue{
			Field:   "verification_status",
			Code:    "deprecated",
			Message: fmt.Sprintf("模板 %q 已废弃，禁止用于新建任务", tpl.ID),
		})
	}

	rawTarget := strings.ToLower(strings.TrimSpace(req.Target))
	if rawTarget == "" {
		rawTarget = "agent_direct"
	}
	target := normalizeWorkflowTarget(rawTarget)
	if target == "" {
		issues = append(issues, WorkflowValidationIssue{
			Field:   "target",
			Code:    "invalid_target",
			Message: fmt.Sprintf("不支持的目标入口 %q（可选: agent_direct / orchestrator / lagrangian_runner）", rawTarget),
		})
	}
	if len(issues) == 0 && !templateSupportsTarget(tpl, target) {
		issues = append(issues, WorkflowValidationIssue{
			Field:   "target",
			Code:    "unsupported_target",
			Message: fmt.Sprintf("模板 %q 未启用执行入口 %q", tpl.ID, target),
		})
	}

	spec := tpl.ContractSpec
	if spec == nil {
		spec = &domain.WorkflowTemplateContractSpec{}
	}

	resolved := map[string]any{}
	strValues := map[string]string{}
	rawInputs := req.Inputs
	if rawInputs == nil {
		rawInputs = map[string]any{}
	}

	declaredNames := map[string]bool{}
	optionalDeclared := map[string]bool{}
	for _, field := range spec.Inputs {
		declaredNames[field.Name] = true
		if !field.Required {
			optionalDeclared[field.Name] = true
		}
		rawVal, provided := rawInputs[field.Name]
		if !provided || isBlankInputValue(rawVal) {
			if field.Default != nil && !isBlankInputValue(field.Default) {
				rawVal = field.Default
				provided = true
			}
		}
		if !provided || isBlankInputValue(rawVal) {
			if field.Required {
				issues = append(issues, WorkflowValidationIssue{
					Field:   field.Name,
					Code:    "required",
					Message: fmt.Sprintf("缺少必填入参「%s」(%s)", field.Label, field.Name),
				})
			}
			continue
		}

		coerced, formatted, verr := validateAndCoerceInputField(field, rawVal)
		if verr != nil {
			issues = append(issues, WorkflowValidationIssue{
				Field:   field.Name,
				Code:    "invalid_value",
				Message: verr.Error(),
			})
			continue
		}
		resolved[field.Name] = coerced
		strValues[field.Name] = formatted
	}

	// Pass through extra caller inputs if they are non-empty (only when template has no strict collision).
	for k, v := range rawInputs {
		if declaredNames[k] || isBlankInputValue(v) {
			continue
		}
		resolved[k] = v
		strValues[k] = formatInputValueString(v)
	}

	if len(issues) > 0 {
		return domain.RenderedWorkflowSpec{}, issues, fmt.Errorf("%w: %s", ErrValidation, issues[0].Message)
	}

	// 对正文与标题执行占位符替换：已声明但未填写的可选字段使用兜底文本；
	// 仅 lagrangian_runner 入口保留内置运行时变量（如 {{workdir}}）；其余未提供值的占位符一律记为阻断错误。
	var unresolved []string
	seenUnresolved := map[string]bool{}
	interpolateWithOptional := func(text, optionalFallback string) string {
		if text == "" {
			return ""
		}
		return templatePlaceholderRe.ReplaceAllStringFunc(text, func(match string) string {
			sub := templatePlaceholderRe.FindStringSubmatch(match)
			if len(sub) < 2 {
				return match
			}
			key := strings.TrimSpace(sub[1])
			if val, ok := strValues[key]; ok {
				return val
			}
			if optionalDeclared[key] {
				return optionalFallback
			}
			// Ignore known internal Runner template tokens when rendering for lagrangian_runner
			if target == "lagrangian_runner" && isRunnerBuiltinVar(key) {
				return match
			}
			if !seenUnresolved[key] {
				seenUnresolved[key] = true
				unresolved = append(unresolved, key)
			}
			return match
		})
	}
	interpolate := func(text string) string {
		return interpolateWithOptional(text, "（未指定）")
	}

	title := strings.TrimSpace(req.TitleOverride)
	if title == "" {
		tplTitle := strings.TrimSpace(spec.TitleTemplate)
		if tplTitle == "" {
			if od := spec.EffectiveOrchestratorDefaults(); od != nil {
				tplTitle = strings.TrimSpace(od.TitleTemplate)
			}
		}
		if tplTitle != "" {
			// 标题模板对未填写的可选占位符替换为空串并清理多余空格，避免标题出现“（未指定）”噪点。
			title = cleanRenderedTitle(interpolateWithOptional(tplTitle, ""))
		}
	}
	if title == "" {
		title = tpl.Name
	}

	lockStr := interpolate(spec.Guardrails.ConcurrencyLock)
	renderedChecks := make([]domain.WorkflowPreflightCheck, 0, len(spec.PreflightChecks))
	for _, chk := range spec.PreflightChecks {
		chk.Title = interpolate(chk.Title)
		chk.Check = interpolate(chk.Check)
		renderedChecks = append(renderedChecks, chk)
	}
	writebackRules := interpolate(spec.OutputContract.WritebackRules)
	summaryFmt := interpolate(spec.OutputContract.SummaryFormat)
	renderedBodyCore := interpolate(tpl.PromptTemplate)
	var renderedSteps []domain.WorkflowStep
	if len(tpl.Steps) > 0 {
		renderedSteps = make([]domain.WorkflowStep, 0, len(tpl.Steps))
		for _, st := range tpl.Steps {
			stCopy := st
			stCopy.Prompt = interpolate(st.Prompt)
			if stCopy.EnvLockKey != "" {
				stCopy.EnvLockKey = interpolate(stCopy.EnvLockKey)
			}
			renderedSteps = append(renderedSteps, stCopy)
		}
	}
	var renderedEdges []domain.WorkflowEdge
	if len(tpl.Edges) > 0 {
		renderedEdges = append([]domain.WorkflowEdge(nil), tpl.Edges...)
	}

	if len(unresolved) > 0 {
		for _, u := range unresolved {
			issues = append(issues, WorkflowValidationIssue{
				Field:   u,
				Code:    "unresolved_placeholder",
				Message: fmt.Sprintf("模板中存在未提供值的占位符 {{%s}}", u),
			})
		}
		return domain.RenderedWorkflowSpec{}, issues, fmt.Errorf("%w: 模板存在未替换占位符: %s", ErrValidation, strings.Join(unresolved, ", "))
	}

	var orchHints *domain.WorkflowOrchestratorDefaults
	if od := spec.EffectiveOrchestratorDefaults(); od != nil {
		oh := *od
		oh.TitleTemplate = title
		orchHints = &oh
	}

	// 按确定性五段式结构拼装标准化执行规范（入参表 -> 前置检查 -> 护栏 -> 正文流程 -> 输出契约），
	// 顶部嵌入 HTML 注释元信息便于后续溯源模板版本与提交 SHA。
	var b strings.Builder
	b.WriteString(fmt.Sprintf("<!-- workflow_template=%s version=%s source=%s commit=%s target=%s -->\n",
		tpl.ID, nonEmpty(tpl.TemplateVersion, "1.0"), nonEmpty(tpl.SourceRelPath, tpl.SourceKind), shortSHA(tpl.SourceCommitSHA), target))
	b.WriteString(fmt.Sprintf("# %s\n\n", title))
	b.WriteString(fmt.Sprintf("> 模板：`%s`（%s） | 核验状态：`%s`", tpl.ID, tpl.Name, tpl.VerificationStatus))
	if tpl.SourceRelPath != "" {
		b.WriteString(fmt.Sprintf(" | 真源：`%s`", tpl.SourceRelPath))
	}
	b.WriteString("\n\n")

	if len(spec.Inputs) > 0 {
		b.WriteString("## 一、已校验输入参数\n\n")
		b.WriteString("| 参数 | 标识 | 值 |\n| --- | --- | --- |\n")
		for _, f := range spec.Inputs {
			valStr := strValues[f.Name]
			if valStr == "" {
				valStr = "（未填 / 可选）"
			}
			b.WriteString(fmt.Sprintf("| %s | `%s` | %s |\n", escapeMarkdownPipe(f.Label), f.Name, escapeMarkdownPipe(valStr)))
		}
		b.WriteString("\n")
	}

	if len(renderedChecks) > 0 {
		b.WriteString("## 二、强制前置就绪检查（Pre-flight Gate）\n\n")
		b.WriteString("执行正式步骤前，必须按顺序完成以下核验；任一项不满足时按其失败策略立即中止，严禁在环境或前置数据未就绪时盲跑全量流程：\n\n")
		for idx, chk := range renderedChecks {
			policyLabel := "立即停止并输出阻塞报告"
			if chk.OnFail == "abort" {
				policyLabel = "直接中止任务并报错"
			}
			b.WriteString(fmt.Sprintf("%d. **%s**（不通过策略：%s）\n   - 检查项：%s\n", idx+1, chk.Title, policyLabel, chk.Check))
		}
		b.WriteString("\n")
	}

	if hasGuardrails(spec.Guardrails, lockStr) {
		b.WriteString("## 三、执行护栏与并发约束\n\n")
		if lockStr != "" {
			b.WriteString(fmt.Sprintf("- **并发互斥锁**：`%s`（同锁冲突时需等待或明确报阻塞，禁止多任务并发踩踏同一测试环境/页面）\n", lockStr))
		}
		if spec.Guardrails.ReadOnly {
			b.WriteString("- **只读红线**：本模板为严格只读模式，严禁修改代码、配置或远端环境状态。\n")
		}
		if spec.Guardrails.MaxRetries > 0 {
			b.WriteString(fmt.Sprintf("- **最大重试上限**：单步失败最多重试 `%d` 次，超过即停止并记录原因。\n", spec.Guardrails.MaxRetries))
		}
		if spec.Guardrails.MaxPollRounds > 0 {
			b.WriteString(fmt.Sprintf("- **最大轮询/续查上限**：最多 `%d` 轮，超过上限立即输出当前汇总并终止续查。\n", spec.Guardrails.MaxPollRounds))
		}
		for _, fa := range spec.Guardrails.ForbiddenActions {
			b.WriteString(fmt.Sprintf("- **禁止事项**：%s\n", fa))
		}
		b.WriteString("\n")
	}

	b.WriteString("## 四、标准执行流程\n\n")
	b.WriteString(renderedBodyCore)
	b.WriteString("\n\n")

	if summaryFmt != "" || len(spec.OutputContract.RequiredSections) > 0 || writebackRules != "" {
		b.WriteString("## 五、固定输出与回填契约\n\n")
		if summaryFmt != "" {
			b.WriteString(fmt.Sprintf("- **首行结论格式**：`%s`\n", summaryFmt))
		}
		if len(spec.OutputContract.RequiredSections) > 0 {
			b.WriteString("- **必需输出章节**：\n")
			for _, sec := range spec.OutputContract.RequiredSections {
				b.WriteString(fmt.Sprintf("  - %s\n", sec))
			}
		}
		if writebackRules != "" {
			b.WriteString(fmt.Sprintf("- **回填与回读要求**：%s\n", writebackRules))
		}
	}

	out := domain.RenderedWorkflowSpec{
		TemplateID:         tpl.ID,
		TemplateName:       tpl.Name,
		TemplateVersion:    tpl.TemplateVersion,
		SourceKind:         tpl.SourceKind,
		SourceKBID:         tpl.SourceKBID,
		SourceRelPath:      tpl.SourceRelPath,
		SourceCommitSHA:    tpl.SourceCommitSHA,
		VerificationStatus: tpl.VerificationStatus,
		Target:             target,
		Title:              title,
		ResolvedInputs:     resolved,
		RenderedBody:       strings.TrimSpace(b.String()),
		RenderedSteps:      renderedSteps,
		RenderedEdges:      renderedEdges,
		ConcurrencyLock:    lockStr,
		OrchestratorHints:  orchHints,
		MulticaHints:       orchHints,
	}
	return out, nil, nil
}

func isBlankInputValue(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) == ""
	case []string:
		return len(cleanStrings(x)) == 0
	case []any:
		return len(x) == 0
	default:
		return false
	}
}

func validateAndCoerceInputField(field domain.WorkflowInputField, raw any) (any, string, error) {
	switch field.Type {
	case "number":
		var num float64
		switch x := raw.(type) {
		case float64:
			num = x
		case float32:
			num = float64(x)
		case int:
			num = float64(x)
		case int64:
			num = float64(x)
		case json.Number:
			parsed, err := x.Float64()
			if err != nil {
				return nil, "", fmt.Errorf("入参「%s」(%s) 必须是数字", field.Label, field.Name)
			}
			num = parsed
		case string:
			parsed, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
			if err != nil {
				return nil, "", fmt.Errorf("入参「%s」(%s) 必须是数字，当前值: %q", field.Label, field.Name, x)
			}
			num = parsed
		default:
			return nil, "", fmt.Errorf("入参「%s」(%s) 必须是数字", field.Label, field.Name)
		}
		if num == float64(int64(num)) {
			return int64(num), strconv.FormatInt(int64(num), 10), nil
		}
		return num, strconv.FormatFloat(num, 'f', -1, 64), nil

	case "boolean":
		var bv bool
		switch x := raw.(type) {
		case bool:
			bv = x
		case string:
			parsed, err := strconv.ParseBool(strings.TrimSpace(x))
			if err != nil {
				return nil, "", fmt.Errorf("入参「%s」(%s) 必须是布尔值 (true/false)，当前值: %q", field.Label, field.Name, x)
			}
			bv = parsed
		default:
			return nil, "", fmt.Errorf("入参「%s」(%s) 必须是布尔值", field.Label, field.Name)
		}
		return bv, strconv.FormatBool(bv), nil

	case "string_list":
		var items []string
		switch x := raw.(type) {
		case []string:
			items = cleanStrings(x)
		case []any:
			for _, it := range x {
				s := strings.TrimSpace(fmt.Sprint(it))
				if s != "" {
					items = append(items, s)
				}
			}
		case string:
			for _, part := range strings.FieldsFunc(x, func(r rune) bool { return r == ',' || r == '\n' || r == ';' }) {
				if p := strings.TrimSpace(part); p != "" {
					items = append(items, p)
				}
			}
		default:
			return nil, "", fmt.Errorf("入参「%s」(%s) 必须是字符串列表", field.Label, field.Name)
		}
		if field.Required && len(items) == 0 {
			return nil, "", fmt.Errorf("缺少必填入参「%s」(%s)", field.Label, field.Name)
		}
		return items, strings.Join(items, ", "), nil

	case "enum":
		s := strings.TrimSpace(formatInputValueString(raw))
		matched := false
		for _, opt := range field.Options {
			if s == opt {
				matched = true
				break
			}
		}
		if !matched {
			return nil, "", fmt.Errorf("入参「%s」(%s) 值 %q 不在允许枚举 [%s] 中", field.Label, field.Name, s, strings.Join(field.Options, ", "))
		}
		return s, s, nil

	default: // string
		s := strings.TrimSpace(formatInputValueString(raw))
		if field.Pattern != "" {
			re, err := regexp.Compile(field.Pattern)
			if err != nil {
				return nil, "", fmt.Errorf("入参「%s」(%s) 模板正则无效: %v", field.Label, field.Name, err)
			}
			if !re.MatchString(s) {
				return nil, "", fmt.Errorf("入参「%s」(%s) 值 %q 不符合格式要求 (%s)", field.Label, field.Name, s, field.Pattern)
			}
		}
		return s, s, nil
	}
}

func formatInputValueString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case []string:
		return strings.Join(cleanStrings(x), ", ")
	case []any:
		parts := make([]string, 0, len(x))
		for _, it := range x {
			if s := strings.TrimSpace(fmt.Sprint(it)); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

func isRunnerBuiltinVar(key string) bool {
	switch key {
	case "prompt", "goal", "repo", "branch", "workdir", "task_id", "run_id":
		return true
	default:
		return false
	}
}

func hasGuardrails(g domain.WorkflowGuardrails, lockStr string) bool {
	return lockStr != "" || g.ReadOnly || g.MaxRetries > 0 || g.MaxPollRounds > 0 || len(g.ForbiddenActions) > 0
}

func escapeMarkdownPipe(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.ReplaceAll(s, "|", "\\|")
}

func cleanRenderedTitle(s string) string {
	s = strings.TrimSpace(s)
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	s = strings.ReplaceAll(s, " （", "（")
	s = strings.ReplaceAll(s, "｜ ", "｜")
	return strings.TrimSpace(s)
}
