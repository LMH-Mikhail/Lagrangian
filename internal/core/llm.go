// 文件职责：管理 LLM 模型配置（Profile）、场景路由（Route）与主备 Failover 调度。
// 关键不变量：凭据密文仅通过 secretStore 加密持久化；调用失败的 Profile 进入进程内 Cooldown 退避，
// 优先调度健康候选模型并在全员降级时仍保留冷却节点作为末位兜底。

package core

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/llm"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
)

// DefaultLLMScenarios 定义平台内置的四个标准模型路由场景。
var DefaultLLMScenarios = []string{"report", "bot", "digest", "knowledge_qa"}

// llmFailureCooldown 为模型调用失败后的默认冷却窗口，避免故障节点持续拖慢主链路响应。
const llmFailureCooldown = 5 * time.Minute

func (s *Service) isLLMProfileCoolingDown(profileID string, now time.Time) bool {
	if profileID == "" {
		return false
	}
	s.llmCooldownMu.RLock()
	until, ok := s.llmCooldownUntil[profileID]
	s.llmCooldownMu.RUnlock()
	return ok && now.Before(until)
}

func (s *Service) markLLMProfileFailed(profileID string, now time.Time) {
	if profileID == "" {
		return
	}
	s.llmCooldownMu.Lock()
	if s.llmCooldownUntil == nil {
		s.llmCooldownUntil = make(map[string]time.Time)
	}
	s.llmCooldownUntil[profileID] = now.Add(llmFailureCooldown)
	s.llmCooldownMu.Unlock()
}

func (s *Service) clearLLMProfileCooldown(profileID string) {
	if profileID == "" {
		return
	}
	s.llmCooldownMu.Lock()
	delete(s.llmCooldownUntil, profileID)
	s.llmCooldownMu.Unlock()
}

// orderLLMCandidates 将健康候选排在处于 Cooldown 的近期失败模型之前；
// 冷却节点仍保留在队列尾部作为兜底，确保所有模型均降级时依然具备恢复探测能力。
// 当调用方显式指定 explicitProfileID 时保持原始顺序，尊重手动覆盖意图。
func (s *Service) orderLLMCandidates(candidates []string, explicitProfileID string) []string {
	if len(candidates) <= 1 || strings.TrimSpace(explicitProfileID) != "" {
		return candidates
	}
	now := time.Now()
	healthy := make([]string, 0, len(candidates))
	cooling := make([]string, 0, len(candidates))
	for _, pid := range candidates {
		if s.isLLMProfileCoolingDown(pid, now) {
			cooling = append(cooling, pid)
		} else {
			healthy = append(healthy, pid)
		}
	}
	if len(healthy) == 0 || len(cooling) == 0 {
		return candidates
	}
	return append(healthy, cooling...)
}

// LLMProfileInput 表示创建或更新 LLM 模型配置的入参载荷。
// Secret 字段仅用于写入加密凭据存储，不会明文落入配置表或随查询返回。
type LLMProfileInput struct {
	Name            string            `json:"name"`
	Driver          string            `json:"driver"` // "openai_compat" | "ollama" | "cli_command"
	BaseURL         string            `json:"base_url"`
	Model           string            `json:"model"`
	Secret          string            `json:"secret"`
	CommandTemplate string            `json:"command_template"`
	TimeoutSec      *int              `json:"timeout_sec"`
	Temperature     *float64          `json:"temperature"`
	MaxTokens       *int              `json:"max_tokens"`
	SupportsTools   *bool             `json:"supports_tools"`
	Enabled         *bool             `json:"enabled"`
	Options         map[string]string `json:"options"`
}

// ListLLMProfiles 返回全部已保存的 LLM 模型配置列表（不含明文密钥）。
func (s *Service) ListLLMProfiles(ctx context.Context) ([]domain.LLMProfile, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	return store.ListLLMProfiles(ctx)
}

// CreateLLMProfile 校验驱动类型与必填参数，将密钥写入加密 secretStore 后持久化配置；
// 创建成功后立即预热 CLI 流式工作进程以消除首次对话冷启动延迟。
func (s *Service) CreateLLMProfile(ctx context.Context, in LLMProfileInput) (domain.LLMProfile, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.LLMProfile{}, err
	}
	name := strings.TrimSpace(in.Name)
	driver := strings.ToLower(strings.TrimSpace(in.Driver))
	if name == "" {
		return domain.LLMProfile{}, fmt.Errorf("%w: 模型配置名称不能为空", ErrValidation)
	}
	if driver != "openai_compat" && driver != "ollama" && driver != "cli_command" {
		return domain.LLMProfile{}, fmt.Errorf("%w: 不支持的 LLM 驱动 %q", ErrValidation, in.Driver)
	}
	if driver == "cli_command" && strings.TrimSpace(in.CommandTemplate) == "" {
		return domain.LLMProfile{}, fmt.Errorf("%w: cli_command 必须填写命令模板 command_template", ErrValidation)
	}
	if driver != "cli_command" && strings.TrimSpace(in.Model) == "" {
		return domain.LLMProfile{}, fmt.Errorf("%w: 模型名称 model 不能为空", ErrValidation)
	}

	id := "llm-" + uuid.NewString()[:8]
	secretRef := ""
	if sec := strings.TrimSpace(in.Secret); sec != "" {
		secretRef = "llm." + id + ".secret"
		if err := s.secretStore.Set(secretRef, sec); err != nil {
			return domain.LLMProfile{}, fmt.Errorf("保存 LLM 凭据失败: %w", err)
		}
	}

	timeoutSec := 60
	if in.TimeoutSec != nil && *in.TimeoutSec > 0 {
		timeoutSec = *in.TimeoutSec
	}
	temp := 0.2
	if in.Temperature != nil && *in.Temperature >= 0 {
		temp = *in.Temperature
	}
	maxTokens := 2048
	if in.MaxTokens != nil && *in.MaxTokens > 0 {
		maxTokens = *in.MaxTokens
	}
	supportsTools := false
	if in.SupportsTools != nil {
		supportsTools = *in.SupportsTools
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	baseURL := strings.TrimSpace(in.BaseURL)
	if driver == "ollama" && baseURL == "" {
		baseURL = "http://127.0.0.1:11434"
	}

	created, err := store.CreateLLMProfile(ctx, domain.LLMProfile{
		ID:              id,
		Name:            name,
		Driver:          driver,
		BaseURL:         baseURL,
		Model:           strings.TrimSpace(in.Model),
		SecretRef:       secretRef,
		CommandTemplate: strings.TrimSpace(in.CommandTemplate),
		TimeoutSec:      timeoutSec,
		Temperature:     temp,
		MaxTokens:       maxTokens,
		SupportsTools:   supportsTools,
		Enabled:         enabled,
		Options:         in.Options,
	})
	if err == nil {
		llm.WarmCLIProfile(created)
	}
	return created, err
}

// UpdateLLMProfile 按局部补丁语义更新已有模型配置与凭据。
// 更新后会主动清除该 Profile 的 Cooldown 并失效旧 CLI 流式会话，使新参数立即生效。
func (s *Service) UpdateLLMProfile(ctx context.Context, id string, in LLMProfileInput) (domain.LLMProfile, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.LLMProfile{}, err
	}
	updated, err := store.UpdateLLMProfile(ctx, strings.TrimSpace(id), func(p *domain.LLMProfile) error {
		if n := strings.TrimSpace(in.Name); n != "" {
			p.Name = n
		}
		if d := strings.ToLower(strings.TrimSpace(in.Driver)); d != "" {
			if d != "openai_compat" && d != "ollama" && d != "cli_command" {
				return fmt.Errorf("%w: 不支持的 LLM 驱动 %q", ErrValidation, d)
			}
			p.Driver = d
		}
		if b := strings.TrimSpace(in.BaseURL); b != "" {
			p.BaseURL = b
		}
		if m := strings.TrimSpace(in.Model); m != "" {
			p.Model = m
		}
		if tpl := strings.TrimSpace(in.CommandTemplate); tpl != "" {
			p.CommandTemplate = tpl
		}
		if in.TimeoutSec != nil && *in.TimeoutSec > 0 {
			p.TimeoutSec = *in.TimeoutSec
		}
		if in.Temperature != nil && *in.Temperature >= 0 {
			p.Temperature = *in.Temperature
		}
		if in.MaxTokens != nil && *in.MaxTokens > 0 {
			p.MaxTokens = *in.MaxTokens
		}
		if in.SupportsTools != nil {
			p.SupportsTools = *in.SupportsTools
		}
		if in.Enabled != nil {
			p.Enabled = *in.Enabled
		}
		if in.Options != nil {
			p.Options = in.Options
		}
		if sec := strings.TrimSpace(in.Secret); sec != "" {
			if p.SecretRef == "" {
				p.SecretRef = "llm." + p.ID + ".secret"
			}
			if err := s.secretStore.Set(p.SecretRef, sec); err != nil {
				return fmt.Errorf("更新 LLM 凭据失败: %w", err)
			}
		}
		s.clearLLMProfileCooldown(p.ID)
		return nil
	})
	if err == nil {
		llm.InvalidateCLIStreamProfile(updated.ID)
		llm.WarmCLIProfile(updated)
	}
	return updated, err
}

// DeleteLLMProfile 删除指定模型配置，并同步清理内存 Cooldown、CLI 进程池及对应加密凭据。
func (s *Service) DeleteLLMProfile(ctx context.Context, id string) error {
	store, _, err := s.requireStore()
	if err != nil {
		return err
	}
	p, err := store.GetLLMProfile(ctx, strings.TrimSpace(id))
	if err != nil {
		return err
	}
	if err := store.DeleteLLMProfile(ctx, p.ID); err != nil {
		return err
	}
	s.clearLLMProfileCooldown(p.ID)
	llm.InvalidateCLIStreamProfile(p.ID)
	if p.SecretRef != "" {
		_ = s.secretStore.Delete(p.SecretRef)
	}
	return nil
}

// WarmCLIProfiles 在服务启动时预热已启用的 stream-json cli_command 模型配置，
// 提前完成认证与进程初始化，减少首次机器人对话的冷启动等待。
func (s *Service) WarmCLIProfiles(ctx context.Context) {
	store, _, err := s.requireStore()
	if err != nil {
		return
	}
	profiles, err := store.ListLLMProfiles(ctx)
	if err != nil {
		return
	}
	for _, p := range profiles {
		llm.WarmCLIProfile(p)
	}
}

// TestLLMProfile 对指定模型执行单次连通性探测，并回写 LastTestedAt/LastError 与 Cooldown 状态。
// 探测失败作为业务结果（OK=false）返回而非协议错误，便于前端展示具体诊断信息。
func (s *Service) TestLLMProfile(ctx context.Context, id, prompt string) (domain.LLMTestResult, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.LLMTestResult{}, err
	}
	p, err := store.GetLLMProfile(ctx, strings.TrimSpace(id))
	if err != nil {
		return domain.LLMTestResult{}, err
	}
	if strings.TrimSpace(prompt) == "" {
		prompt = "请仅回复 OK"
	}
	prov, err := s.buildLLMProvider(p)
	if err != nil {
		return domain.LLMTestResult{OK: false, Model: p.Model, Error: err.Error()}, nil
	}
	start := time.Now()
	out, genErr := prov.Generate(ctx, prompt, components.GenerateOptions{
		Model:       p.Model,
		Temperature: 0.1,
		MaxTokens:   128,
	})
	elapsed := time.Since(start).Milliseconds()
	now := time.Now().UTC()
	_, _ = store.UpdateLLMProfile(ctx, p.ID, func(cur *domain.LLMProfile) error {
		cur.LastTestedAt = &now
		if genErr != nil {
			cur.LastError = genErr.Error()
		} else {
			cur.LastError = ""
		}
		return nil
	})
	if genErr != nil {
		s.markLLMProfileFailed(p.ID, time.Now())
		return domain.LLMTestResult{OK: false, Model: p.Model, LatencyMS: elapsed, Error: genErr.Error()}, nil
	}
	s.clearLLMProfileCooldown(p.ID)
	preview := out
	if len([]rune(preview)) > 200 {
		preview = string([]rune(preview)[:200]) + "…"
	}
	return domain.LLMTestResult{OK: true, Model: p.Model, LatencyMS: elapsed, Preview: preview}, nil
}

// ListLLMRoutes 返回全部内置场景的路由映射；未配置持久化的场景以空绑定占位补齐。
func (s *Service) ListLLMRoutes(ctx context.Context) ([]domain.LLMRoute, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	saved, err := store.ListLLMRoutes(ctx)
	if err != nil {
		return nil, err
	}
	byScenario := map[string]domain.LLMRoute{}
	for _, r := range saved {
		byScenario[r.Scenario] = r
	}
	out := make([]domain.LLMRoute, 0, len(DefaultLLMScenarios))
	for _, sc := range DefaultLLMScenarios {
		if r, ok := byScenario[sc]; ok {
			out = append(out, r)
		} else {
			out = append(out, domain.LLMRoute{Scenario: sc})
		}
	}
	return out, nil
}

// UpdateLLMRoutes 校验场景合法性并批量更新各场景的主模型与备用模型绑定。
func (s *Service) UpdateLLMRoutes(ctx context.Context, routes []domain.LLMRoute) ([]domain.LLMRoute, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	validScenario := map[string]bool{"report": true, "bot": true, "digest": true, "knowledge_qa": true}
	clean := make([]domain.LLMRoute, 0, len(routes))
	for _, r := range routes {
		sc := strings.ToLower(strings.TrimSpace(r.Scenario))
		if !validScenario[sc] {
			return nil, fmt.Errorf("%w: 不支持的路由场景 %q", ErrValidation, r.Scenario)
		}
		clean = append(clean, domain.LLMRoute{
			Scenario:          sc,
			ProfileID:         strings.TrimSpace(r.ProfileID),
			FallbackProfileID: strings.TrimSpace(r.FallbackProfileID),
		})
	}
	if _, err := store.UpsertLLMRoutes(ctx, clean); err != nil {
		return nil, err
	}
	return s.ListLLMRoutes(ctx)
}

// GenerateWithLLM 按「显式指定 -> 场景主模型 -> 场景备用模型」顺序解析候选并执行文本生成，
// 结合 Cooldown 实现主备自动 Failover，返回生成文本与实际命中的模型配置。
func (s *Service) GenerateWithLLM(ctx context.Context, scenario, explicitProfileID, prompt string, opts components.GenerateOptions) (string, domain.LLMProfile, error) {
	return s.GenerateWithLLMObserved(ctx, scenario, explicitProfileID, prompt, opts, nil)
}

// GenerateWithLLMObserved 在 GenerateWithLLM 的 Failover 链路基础上，通过 onAttempt 回调
// 实时上报每次尝试的生命周期事件（"trying" / "succeeded" / "failed"），供长耗时任务展示进度。
// 若上下文已被主动取消（ctx.Err() != nil），立即终止重试且不误将当前模型标记为故障冷却。
func (s *Service) GenerateWithLLMObserved(
	ctx context.Context,
	scenario, explicitProfileID, prompt string,
	opts components.GenerateOptions,
	onAttempt func(event, profileName, model, detail string),
) (string, domain.LLMProfile, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return "", domain.LLMProfile{}, err
	}
	candidates := make([]string, 0, 3)
	if id := strings.TrimSpace(explicitProfileID); id != "" {
		candidates = append(candidates, id)
	}
	if routes, err := store.ListLLMRoutes(ctx); err == nil {
		for _, r := range routes {
			if r.Scenario == scenario {
				if r.ProfileID != "" && r.ProfileID != explicitProfileID {
					candidates = append(candidates, r.ProfileID)
				}
				if r.FallbackProfileID != "" && r.FallbackProfileID != r.ProfileID && r.FallbackProfileID != explicitProfileID {
					candidates = append(candidates, r.FallbackProfileID)
				}
				break
			}
		}
	}
	if len(candidates) == 0 {
		return "", domain.LLMProfile{}, fmt.Errorf("%w: 场景 %q 尚未绑定可用模型", ErrValidation, scenario)
	}
	candidates = s.orderLLMCandidates(candidates, explicitProfileID)

	var lastErr error
	for _, pid := range candidates {
		if ctx.Err() != nil {
			return "", domain.LLMProfile{}, ctx.Err()
		}
		p, err := store.GetLLMProfile(ctx, pid)
		if err != nil || !p.Enabled {
			continue
		}
		prov, err := s.buildLLMProvider(p)
		if err != nil {
			lastErr = err
			if onAttempt != nil {
				onAttempt("failed", p.Name, p.Model, err.Error())
			}
			continue
		}
		if onAttempt != nil {
			onAttempt("trying", p.Name, p.Model, "")
		}
		out, err := prov.Generate(ctx, prompt, opts)
		if err == nil {
			s.clearLLMProfileCooldown(p.ID)
			if p.LastError != "" {
				_, _ = store.UpdateLLMProfile(ctx, p.ID, func(cur *domain.LLMProfile) error {
					cur.LastError = ""
					return nil
				})
			}
			if onAttempt != nil {
				onAttempt("succeeded", p.Name, p.Model, "")
			}
			return out, p, nil
		}
		if ctx.Err() != nil {
			return "", domain.LLMProfile{}, ctx.Err()
		}
		lastErr = err
		s.markLLMProfileFailed(p.ID, time.Now())
		log.Printf("[llm] scenario=%s profile=%s failed (%v); cooling down %s", scenario, p.Name, err, llmFailureCooldown)
		if onAttempt != nil {
			onAttempt("failed", p.Name, p.Model, err.Error())
		}
		_, _ = store.UpdateLLMProfile(ctx, p.ID, func(cur *domain.LLMProfile) error {
			cur.LastError = err.Error()
			return nil
		})
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("场景 %q 绑定的模型均未启用或不存在", scenario)
	}
	return "", domain.LLMProfile{}, lastErr
}

// ChatWithToolsLLM 按场景主备路由与 Cooldown 顺序调用支持原生 Tool Calling 的模型驱动。
// 不实现 ToolCallingLLMProvider 的驱动会被跳过并继续尝试后续备选模型，避免单点能力不足阻断对话。
func (s *Service) ChatWithToolsLLM(
	ctx context.Context,
	scenario, explicitProfileID string,
	messages []components.ChatMessage,
	tools []components.ToolDefinition,
	opts components.GenerateOptions,
) (components.ChatResponse, domain.LLMProfile, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return components.ChatResponse{}, domain.LLMProfile{}, err
	}
	candidates := make([]string, 0, 3)
	if id := strings.TrimSpace(explicitProfileID); id != "" {
		candidates = append(candidates, id)
	}
	if routes, err := store.ListLLMRoutes(ctx); err == nil {
		for _, r := range routes {
			if r.Scenario == scenario {
				if r.ProfileID != "" && r.ProfileID != explicitProfileID {
					candidates = append(candidates, r.ProfileID)
				}
				if r.FallbackProfileID != "" && r.FallbackProfileID != r.ProfileID && r.FallbackProfileID != explicitProfileID {
					candidates = append(candidates, r.FallbackProfileID)
				}
				break
			}
		}
	}
	if len(candidates) == 0 {
		return components.ChatResponse{}, domain.LLMProfile{}, fmt.Errorf("%w: 场景 %q 尚未绑定可用模型", ErrValidation, scenario)
	}
	candidates = s.orderLLMCandidates(candidates, explicitProfileID)

	var lastErr error
	for _, pid := range candidates {
		if ctx.Err() != nil {
			return components.ChatResponse{}, domain.LLMProfile{}, ctx.Err()
		}
		p, err := store.GetLLMProfile(ctx, pid)
		if err != nil || !p.Enabled {
			continue
		}
		prov, err := s.buildLLMProvider(p)
		if err != nil {
			lastErr = err
			continue
		}
		tcProv, ok := prov.(components.ToolCallingLLMProvider)
		if !ok {
			lastErr = fmt.Errorf("模型 %q (%s) 不支持原生 Tool Calling", p.Name, p.Driver)
			continue
		}
		resp, err := tcProv.ChatWithTools(ctx, messages, tools, opts)
		if err == nil {
			s.clearLLMProfileCooldown(p.ID)
			if p.LastError != "" {
				_, _ = store.UpdateLLMProfile(ctx, p.ID, func(cur *domain.LLMProfile) error {
					cur.LastError = ""
					return nil
				})
			}
			return resp, p, nil
		}
		if ctx.Err() != nil {
			return components.ChatResponse{}, domain.LLMProfile{}, ctx.Err()
		}
		lastErr = err
		s.markLLMProfileFailed(p.ID, time.Now())
		log.Printf("[llm] scenario=%s profile=%s chat_with_tools failed (%v); cooling down %s", scenario, p.Name, err, llmFailureCooldown)
		_, _ = store.UpdateLLMProfile(ctx, p.ID, func(cur *domain.LLMProfile) error {
			cur.LastError = err.Error()
			return nil
		})
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("场景 %q 绑定的模型均未启用或不支持 Tool Calling", scenario)
	}
	return components.ChatResponse{}, domain.LLMProfile{}, lastErr
}

// buildLLMProvider 按需从加密 secretStore 解析凭据并实例化对应 L2 驱动，确保密钥不常驻配置结构。
func (s *Service) buildLLMProvider(p domain.LLMProfile) (components.LLMProvider, error) {
	sec := ""
	if p.SecretRef != "" && s.secretStore != nil {
		v, err := s.secretStore.Get(p.SecretRef)
		if err != nil && err != secrets.ErrNotFound {
			return nil, fmt.Errorf("读取 LLM 凭据失败: %w", err)
		}
		sec = v
	}
	return llm.NewProvider(p, sec)
}
