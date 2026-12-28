// Package llm 实现面向大语言模型后端的 L2 components.LLMProvider 与
// components.ToolCallingLLMProvider 适配器，支持三种驱动：
//   - openai_compat：OpenAI 兼容 Chat Completions API（含推理模型思考链耗尽 max_tokens 自动扩容重试）；
//   - ollama：本地/远端 Ollama /api/chat（默认显式 think=false 抑制多余思考耗时，兼容原生 tool_calls）；
//   - cli_command：本地 CLI 模型封装（支持一次性命令行调用、常驻 NDJSON stream-json 预热池、
//     以及面向非原生 Tool Calling CLI 的紧凑 JSON 协议桥接与多层响应解包）。
//
// 凭据保护：API Key 仅由 L1 解密后通过内存参数注入，不写入日志与健康状态明细。
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// NewProvider 根据持久化的 LLMProfile 与解密后的密钥构造对应的 LLMProvider 实例。
func NewProvider(profile domain.LLMProfile, secret string) (components.LLMProvider, error) {
	driver := strings.ToLower(strings.TrimSpace(profile.Driver))
	timeout := time.Duration(profile.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	switch driver {
	case "openai_compat":
		return &openAICompatProvider{
			profile: profile,
			apiKey:  strings.TrimSpace(secret),
			client:  &http.Client{Timeout: timeout},
		}, nil
	case "ollama":
		return &ollamaProvider{
			profile: profile,
			apiKey:  strings.TrimSpace(secret),
			client:  &http.Client{Timeout: timeout},
		}, nil
	case "cli_command":
		return &cliProvider{
			profile: profile,
			timeout: timeout,
		}, nil
	default:
		return nil, fmt.Errorf("不支持的 LLM 驱动 %q（支持 openai_compat / ollama / cli_command）", profile.Driver)
	}
}

// --- 1. OpenAI-Compatible Provider ---

type openAICompatProvider struct {
	profile domain.LLMProfile
	apiKey  string
	client  *http.Client
}

func (p *openAICompatProvider) ID() string              { return p.profile.ID }
func (p *openAICompatProvider) Kind() components.Kind   { return components.KindLLMProvider }
func (p *openAICompatProvider) Driver() string          { return "openai_compat" }
func (p *openAICompatProvider) Name() string            { return p.profile.Name }
func (p *openAICompatProvider) Health(_ context.Context) components.Status {
	state := components.HealthReady
	detail := fmt.Sprintf("openai_compat · %s @ %s", p.profile.Model, p.profile.BaseURL)
	if !p.profile.Enabled {
		state = components.HealthDisabled
		detail = "已停用"
	} else if p.profile.LastError != "" {
		state = components.HealthDegraded
		detail = p.profile.LastError
	}
	return components.Status{
		ID: p.profile.ID, Kind: components.KindLLMProvider, Driver: p.Driver(),
		Name: p.profile.Name, Enabled: p.profile.Enabled, State: state, Detail: detail, CheckedAt: time.Now().UTC(),
	}
}

// isEffectivelyEmptyContent 判断模型正文去除常见 Markdown 装饰符后是否几乎为空，
// 用于识别推理模型在思考链阶段耗尽 max_tokens、未输出有效正文的情况。
func isEffectivelyEmptyContent(s string) bool {
	cleaned := strings.TrimSpace(strings.Trim(s, "#*-_`> \t\r\n"))
	return len([]rune(cleaned)) < 4
}

// Generate 调用 OpenAI 兼容 /chat/completions 接口执行单轮生成。
// 上游兼容策略：若推理模型因 reasoning_content 耗尽输出预算导致 finish_reason=="length" 且正文实质为空，
// 首次尝试会自动倍增 max_tokens（下限 8192、上限 16384）重试一次，避免返回残缺空文本。
func (p *openAICompatProvider) Generate(ctx context.Context, prompt string, opts components.GenerateOptions) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(p.profile.BaseURL), "/")
	if base == "" {
		return "", errors.New("openai_compat 缺少 base_url")
	}
	endpoint := base + "/chat/completions"
	if !strings.HasSuffix(base, "/v1") && !strings.Contains(base, "/chat/completions") {
		endpoint = base + "/v1/chat/completions"
	} else if strings.HasSuffix(base, "/chat/completions") {
		endpoint = base
	}

	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = strings.TrimSpace(p.profile.Model)
	}
	if model == "" {
		return "", errors.New("未指定模型名称 model")
	}
	temp := opts.Temperature
	if temp <= 0 {
		temp = p.profile.Temperature
	}
	maxTokens := p.profile.MaxTokens
	if opts.MaxTokens > 0 {
		if opts.MaxTokens <= 256 || opts.MaxTokens > maxTokens {
			maxTokens = opts.MaxTokens
		}
	}
	if maxTokens <= 0 {
		maxTokens = 4096
	}

	msgs := make([]map[string]string, 0, 2)
	if sys := strings.TrimSpace(opts.System); sys != "" {
		msgs = append(msgs, map[string]string{"role": "system", "content": sys})
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": prompt})

	curMaxTokens := maxTokens
	for attempt := 0; attempt < 2; attempt++ {
		bodyBytes, err := json.Marshal(map[string]any{
			"model":       model,
			"messages":    msgs,
			"temperature": temp,
			"max_tokens":  curMaxTokens,
			"stream":      false,
		})
		if err != nil {
			return "", err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		if p.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+p.apiKey)
		}

		resp, err := p.client.Do(req)
		if err != nil {
			return "", fmt.Errorf("请求 OpenAI 兼容接口失败: %w", err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()

		if resp.StatusCode >= 300 {
			return "", fmt.Errorf("OpenAI 兼容接口返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}

		var decoded struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Message      struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
				TotalTokens      int `json:"total_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return "", fmt.Errorf("解析 OpenAI 兼容响应失败: %w", err)
		}
		if decoded.Error != nil && decoded.Error.Message != "" {
			return "", errors.New(decoded.Error.Message)
		}
		if len(decoded.Choices) == 0 {
			return "", errors.New("模型返回空 choices")
		}
		ch0 := decoded.Choices[0]
		content := strings.TrimSpace(ch0.Message.Content)
		log.Printf(
			"[llm/openai_compat] profile=%s model=%s max_tokens=%d finish_reason=%q content_bytes=%d reasoning_bytes=%d usage=(prompt=%d, completion=%d, total=%d)",
			p.profile.Name,
			model,
			curMaxTokens,
			ch0.FinishReason,
			len(content),
			len(ch0.Message.ReasoningContent),
			decoded.Usage.PromptTokens,
			decoded.Usage.CompletionTokens,
			decoded.Usage.TotalTokens,
		)

		reasoningExhausted := strings.EqualFold(ch0.FinishReason, "length") &&
			len(ch0.Message.ReasoningContent) > 0 &&
			isEffectivelyEmptyContent(content)
		if reasoningExhausted {
			if attempt == 0 && curMaxTokens < 16384 {
				nextMax := curMaxTokens * 2
				if nextMax < 8192 {
					nextMax = 8192
				}
				if nextMax > 16384 {
					nextMax = 16384
				}
				log.Printf("[llm/openai_compat] profile=%s model=%s reasoning exhausted max_tokens=%d, retrying with max_tokens=%d",
					p.profile.Name, model, curMaxTokens, nextMax)
				curMaxTokens = nextMax
				continue
			}
			return "", fmt.Errorf("模型思考链耗尽输出上限（max_tokens=%d, reasoning=%dB），未生成有效正文", curMaxTokens, len(ch0.Message.ReasoningContent))
		}
		return content, nil
	}
	return "", errors.New("模型未返回有效内容")
}

// ChatWithTools 适配 OpenAI 标准 function/tool calling 协议，将平台中性 ChatMessage 与
// ToolDefinition 编码为上游 wire 格式，并将返回的 tool_calls 规范化回统一结构（缺失 id 时补齐默认编号）。
func (p *openAICompatProvider) ChatWithTools(ctx context.Context, messages []components.ChatMessage, tools []components.ToolDefinition, opts components.GenerateOptions) (components.ChatResponse, error) {
	base := strings.TrimRight(strings.TrimSpace(p.profile.BaseURL), "/")
	if base == "" {
		return components.ChatResponse{}, errors.New("openai_compat 缺少 base_url")
	}
	endpoint := base + "/chat/completions"
	if !strings.HasSuffix(base, "/v1") && !strings.Contains(base, "/chat/completions") {
		endpoint = base + "/v1/chat/completions"
	} else if strings.HasSuffix(base, "/chat/completions") {
		endpoint = base
	}

	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = strings.TrimSpace(p.profile.Model)
	}
	if model == "" {
		return components.ChatResponse{}, errors.New("未指定模型名称 model")
	}
	temp := opts.Temperature
	if temp <= 0 {
		temp = p.profile.Temperature
	}
	maxTokens := p.profile.MaxTokens
	if opts.MaxTokens > 0 {
		if opts.MaxTokens <= 256 || opts.MaxTokens > maxTokens {
			maxTokens = opts.MaxTokens
		}
	}
	if maxTokens <= 0 {
		maxTokens = 4096
	}

	wireMsgs := make([]map[string]any, 0, len(messages)+1)
	if sys := strings.TrimSpace(opts.System); sys != "" {
		wireMsgs = append(wireMsgs, map[string]any{"role": "system", "content": sys})
	}
	for _, m := range messages {
		entry := map[string]any{"role": m.Role}
		if m.Content != "" || len(m.ToolCalls) == 0 {
			entry["content"] = m.Content
		}
		if m.ToolCallID != "" {
			entry["tool_call_id"] = m.ToolCallID
		}
		if m.ToolName != "" {
			entry["name"] = m.ToolName
		}
		if len(m.ToolCalls) > 0 {
			tcs := make([]map[string]any, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				args := strings.TrimSpace(tc.Arguments)
				if args == "" {
					args = "{}"
				}
				tcs = append(tcs, map[string]any{
					"id":   tc.ID,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": args,
					},
				})
			}
			entry["tool_calls"] = tcs
		}
		wireMsgs = append(wireMsgs, entry)
	}

	payload := map[string]any{
		"model":       model,
		"messages":    wireMsgs,
		"temperature": temp,
		"max_tokens":  maxTokens,
		"stream":      false,
	}
	if len(tools) > 0 {
		wireTools := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			wireTools = append(wireTools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  params,
				},
			})
		}
		payload["tools"] = wireTools
		payload["tool_choice"] = "auto"
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return components.ChatResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return components.ChatResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return components.ChatResponse{}, fmt.Errorf("请求 OpenAI 兼容接口失败: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		return components.ChatResponse{}, fmt.Errorf("OpenAI 兼容接口返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var decoded struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return components.ChatResponse{}, fmt.Errorf("解析 OpenAI 兼容响应失败: %w", err)
	}
	if decoded.Error != nil && decoded.Error.Message != "" {
		return components.ChatResponse{}, errors.New(decoded.Error.Message)
	}
	if len(decoded.Choices) == 0 {
		return components.ChatResponse{}, errors.New("模型返回空 choices")
	}
	ch0 := decoded.Choices[0]
	out := components.ChatResponse{
		Content:      strings.TrimSpace(ch0.Message.Content),
		FinishReason: ch0.FinishReason,
	}
	for i, tc := range ch0.Message.ToolCalls {
		id := strings.TrimSpace(tc.ID)
		if id == "" {
			id = fmt.Sprintf("call_%d", i+1)
		}
		out.ToolCalls = append(out.ToolCalls, components.ToolCall{
			ID:        id,
			Name:      strings.TrimSpace(tc.Function.Name),
			Arguments: tc.Function.Arguments,
		})
	}
	log.Printf(
		"[llm/openai_compat/tools] profile=%s model=%s max_tokens=%d finish_reason=%q tool_calls=%d content_bytes=%d reasoning_bytes=%d usage=(prompt=%d, completion=%d, total=%d)",
		p.profile.Name,
		model,
		maxTokens,
		ch0.FinishReason,
		len(out.ToolCalls),
		len(out.Content),
		len(ch0.Message.ReasoningContent),
		decoded.Usage.PromptTokens,
		decoded.Usage.CompletionTokens,
		decoded.Usage.TotalTokens,
	)
	return out, nil
}

// --- 2. Ollama Provider ---

type ollamaProvider struct {
	profile domain.LLMProfile
	apiKey  string
	client  *http.Client
}

func (p *ollamaProvider) ID() string              { return p.profile.ID }
func (p *ollamaProvider) Kind() components.Kind   { return components.KindLLMProvider }
func (p *ollamaProvider) Driver() string          { return "ollama" }
func (p *ollamaProvider) Name() string            { return p.profile.Name }
func (p *ollamaProvider) Health(_ context.Context) components.Status {
	state := components.HealthReady
	detail := fmt.Sprintf("ollama · %s @ %s", p.profile.Model, p.profile.BaseURL)
	if !p.profile.Enabled {
		state = components.HealthDisabled
		detail = "已停用"
	} else if p.profile.LastError != "" {
		state = components.HealthDegraded
		detail = p.profile.LastError
	}
	return components.Status{
		ID: p.profile.ID, Kind: components.KindLLMProvider, Driver: p.Driver(),
		Name: p.profile.Name, Enabled: p.profile.Enabled, State: state, Detail: detail, CheckedAt: time.Now().UTC(),
	}
}

// Generate 调用 Ollama /api/chat（默认显式设置 think=false 关闭冗长思考输出，兼顾本地响应速度）。
func (p *ollamaProvider) Generate(ctx context.Context, prompt string, opts components.GenerateOptions) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(p.profile.BaseURL), "/")
	if base == "" {
		base = "http://127.0.0.1:11434"
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = strings.TrimSpace(p.profile.Model)
	}
	if model == "" {
		return "", errors.New("未指定 Ollama 模型名称")
	}

	msgs := make([]map[string]string, 0, 2)
	if sys := strings.TrimSpace(opts.System); sys != "" {
		msgs = append(msgs, map[string]string{"role": "system", "content": sys})
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": prompt})

	temp := opts.Temperature
	if temp <= 0 {
		temp = p.profile.Temperature
	}
	payload := map[string]any{
		"model":    model,
		"messages": msgs,
		"stream":   false,
		"think":    false,
		"options": map[string]any{
			"temperature": temp,
		},
	}
	if p.profile.MaxTokens > 0 {
		payload["options"].(map[string]any)["num_predict"] = p.profile.MaxTokens
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/chat", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("请求 Ollama 接口失败: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("Ollama 返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var decoded struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Response string `json:"response"`
		Error    string `json:"error"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return "", fmt.Errorf("解析 Ollama 响应失败: %w", err)
	}
	if decoded.Error != "" {
		return "", errors.New(decoded.Error)
	}
	text := strings.TrimSpace(decoded.Message.Content)
	if text == "" {
		text = strings.TrimSpace(decoded.Response)
	}
	if text == "" {
		return "", errors.New("Ollama 返回空内容")
	}
	return text, nil
}

// ChatWithTools 适配 Ollama 原生 tool_calls 协议：注意 Ollama 要求历史消息中 function.arguments
// 为 JSON 对象而非字符串，且返回不含 tool_call_id，需在适配层完成双向格式转换。
func (p *ollamaProvider) ChatWithTools(ctx context.Context, messages []components.ChatMessage, tools []components.ToolDefinition, opts components.GenerateOptions) (components.ChatResponse, error) {
	base := strings.TrimRight(strings.TrimSpace(p.profile.BaseURL), "/")
	if base == "" {
		base = "http://127.0.0.1:11434"
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = strings.TrimSpace(p.profile.Model)
	}
	if model == "" {
		return components.ChatResponse{}, errors.New("未指定 Ollama 模型名称")
	}
	wireMsgs := make([]map[string]any, 0, len(messages)+1)
	if sys := strings.TrimSpace(opts.System); sys != "" {
		wireMsgs = append(wireMsgs, map[string]any{"role": "system", "content": sys})
	}
	for _, m := range messages {
		entry := map[string]any{"role": m.Role, "content": m.Content}
		if len(m.ToolCalls) > 0 {
			tcs := make([]map[string]any, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				var argObj any = map[string]any{}
				if strings.TrimSpace(tc.Arguments) != "" {
					_ = json.Unmarshal([]byte(tc.Arguments), &argObj)
				}
				tcs = append(tcs, map[string]any{
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": argObj,
					},
				})
			}
			entry["tool_calls"] = tcs
		}
		wireMsgs = append(wireMsgs, entry)
	}
	temp := opts.Temperature
	if temp <= 0 {
		temp = p.profile.Temperature
	}
	payload := map[string]any{
		"model":    model,
		"messages": wireMsgs,
		"stream":   false,
		"think":    false,
		"options": map[string]any{
			"temperature": temp,
		},
	}
	maxTokens := p.profile.MaxTokens
	if opts.MaxTokens > maxTokens {
		maxTokens = opts.MaxTokens
	}
	if maxTokens > 0 {
		payload["options"].(map[string]any)["num_predict"] = maxTokens
	}
	if len(tools) > 0 {
		wireTools := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			wireTools = append(wireTools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  params,
				},
			})
		}
		payload["tools"] = wireTools
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return components.ChatResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/chat", bytes.NewReader(bodyBytes))
	if err != nil {
		return components.ChatResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return components.ChatResponse{}, fmt.Errorf("请求 Ollama 接口失败: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		return components.ChatResponse{}, fmt.Errorf("Ollama 返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var decoded struct {
		Message struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		DoneReason string `json:"done_reason"`
		Error      string `json:"error"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return components.ChatResponse{}, fmt.Errorf("解析 Ollama 响应失败: %w", err)
	}
	if decoded.Error != "" {
		return components.ChatResponse{}, errors.New(decoded.Error)
	}
	out := components.ChatResponse{
		Content:      strings.TrimSpace(decoded.Message.Content),
		FinishReason: decoded.DoneReason,
	}
	for i, tc := range decoded.Message.ToolCalls {
		args := strings.TrimSpace(string(tc.Function.Arguments))
		if args == "" {
			args = "{}"
		}
		out.ToolCalls = append(out.ToolCalls, components.ToolCall{
			ID:        fmt.Sprintf("ollama_call_%d", i+1),
			Name:      strings.TrimSpace(tc.Function.Name),
			Arguments: args,
		})
	}
	return out, nil
}

// --- 3. Local CLI Command Provider ---

type cliProvider struct {
	profile domain.LLMProfile
	timeout time.Duration
}

func (p *cliProvider) ID() string              { return p.profile.ID }
func (p *cliProvider) Kind() components.Kind   { return components.KindLLMProvider }
func (p *cliProvider) Driver() string          { return "cli_command" }
func (p *cliProvider) Name() string            { return p.profile.Name }
func (p *cliProvider) Health(_ context.Context) components.Status {
	state := components.HealthReady
	detail := "cli_command · " + p.profile.CommandTemplate
	if !p.profile.Enabled {
		state = components.HealthDisabled
		detail = "已停用"
	} else if p.profile.LastError != "" {
		state = components.HealthDegraded
		detail = p.profile.LastError
	}
	return components.Status{
		ID: p.profile.ID, Kind: components.KindLLMProvider, Driver: p.Driver(),
		Name: p.profile.Name, Enabled: p.profile.Enabled, State: state, Detail: detail, CheckedAt: time.Now().UTC(),
	}
}

// Generate 按 CommandTemplate 调用本地 CLI 模型：
// 若模板启用了双向 stream-json，则复用常驻预热池以消除进程冷启动延迟；
// 否则按引号安全切分参数，支持 {{model}} / {{prompt}} 占位符（未声明 {{prompt}} 时通过 stdin 传入）。
func (p *cliProvider) Generate(ctx context.Context, prompt string, opts components.GenerateOptions) (string, error) {
	tpl := strings.TrimSpace(p.profile.CommandTemplate)
	if tpl == "" {
		return "", errors.New("cli_command 缺少 command_template")
	}
	fullPrompt := prompt
	if sys := strings.TrimSpace(opts.System); sys != "" {
		fullPrompt = sys + "\n\n" + prompt
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = strings.TrimSpace(p.profile.Model)
	}

	if isStreamJSONCLITemplate(tpl) {
		bin, args, sig, err := resolveStreamJSONCommand(tpl, model)
		if err != nil {
			return "", err
		}
		w, warm, err := defaultCLIStreamPool.Checkout(p.profile.ID, bin, args, sig)
		if err != nil {
			return "", err
		}
		start := time.Now()
		out, err := w.Turn(ctx, fullPrompt, p.timeout)
		retriedCold := false
		if err != nil && warm && ctx.Err() == nil && isRetryableWarmWorkerError(err) {
			prevPID := w.pid()
			w.Close()
			log.Printf("[llm/cli_stream] retrying with fresh cold worker after warm worker error profile=%s bin=%s prev_pid=%d err=%v",
				p.profile.Name, bin, prevPID, err)
			poolKey := defaultCLIStreamPool.poolKey(p.profile.ID, sig)
			if fresh, serr := spawnStreamWorker(p.profile.ID, poolKey, bin, args); serr == nil {
				w = fresh
				warm = false
				retriedCold = true
				out, err = w.Turn(ctx, fullPrompt, p.timeout)
			}
		}
		w.Close()
		elapsedMS := time.Since(start).Milliseconds()
		if err != nil {
			return "", err
		}
		log.Printf(
			"[llm/cli_command/stream_json] profile=%s model=%s warm=%v retried_cold=%v prompt_bytes=%d elapsed_ms=%d out_bytes=%d",
			p.profile.Name, model, warm, retriedCold, len(fullPrompt), elapsedMS, len(out),
		)
		return out, nil
	}

	fields := splitCommandArgs(tpl)
	if len(fields) == 0 {
		return "", errors.New("command_template 无效")
	}

	usedPromptPlaceholder := false
	args := make([]string, 0, len(fields)-1)
	for _, tok := range fields[1:] {
		replaced := strings.ReplaceAll(tok, "{{model}}", model)
		if strings.Contains(replaced, "{{prompt}}") {
			replaced = strings.ReplaceAll(replaced, "{{prompt}}", fullPrompt)
			usedPromptPlaceholder = true
		}
		args = append(args, replaced)
	}

	runCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, fields[0], args...)
	if !usedPromptPlaceholder {
		cmd.Stdin = strings.NewReader(fullPrompt)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("CLI 模型执行失败 (%s): %s", fields[0], msg)
	}
	out := strings.TrimSpace(stdout.String())
	if out == "" {
		return "", errors.New("CLI 模型返回空输出")
	}
	return out, nil
}

var _ components.ToolCallingLLMProvider = (*cliProvider)(nil)

func (p *cliProvider) ChatWithTools(
	ctx context.Context,
	messages []components.ChatMessage,
	tools []components.ToolDefinition,
	opts components.GenerateOptions,
) (components.ChatResponse, error) {
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = strings.TrimSpace(p.profile.Model)
	}

	if tpl := strings.TrimSpace(p.profile.CommandTemplate); isStreamJSONCLITemplate(tpl) {
		return p.chatWithToolsStreamJSON(ctx, tpl, model, messages, tools, opts)
	}

	prompt := buildCLIToolChatPrompt(messages, tools, opts.System)
	start := time.Now()
	raw, err := p.Generate(ctx, prompt, components.GenerateOptions{
		Model:       opts.Model,
		Temperature: opts.Temperature,
		MaxTokens:   opts.MaxTokens,
	})
	elapsedMS := time.Since(start).Milliseconds()
	if err != nil {
		return components.ChatResponse{}, err
	}
	resp := parseCLIToolChatResponse(raw, tools)
	log.Printf(
		"[llm/cli_command/tools] profile=%s model=%s prompt_bytes=%d elapsed_ms=%d finish_reason=%q tool_calls=%d content_bytes=%d",
		p.profile.Name,
		model,
		len(prompt),
		elapsedMS,
		resp.FinishReason,
		len(resp.ToolCalls),
		len(resp.Content),
	)
	return resp, nil
}

// chatWithToolsStreamJSON 在常驻 NDJSON CLI 进程上执行多轮 Tool Calling：
// 若 ctx 绑定了会话槽位且同一 poolKey 的 worker 仍存活，则在第 2 轮起只投递增量工具结果；
// 任何异常都会立即销毁损坏的 worker 并清空会话绑定，避免状态错位。
func (p *cliProvider) chatWithToolsStreamJSON(
	ctx context.Context,
	tpl, model string,
	messages []components.ChatMessage,
	tools []components.ToolDefinition,
	opts components.GenerateOptions,
) (components.ChatResponse, error) {
	bin, args, sig, err := resolveStreamJSONCommand(tpl, model)
	if err != nil {
		return components.ChatResponse{}, err
	}
	poolKey := defaultCLIStreamPool.poolKey(p.profile.ID, sig)
	sess := getCLISession(ctx)

	var w *streamWorker
	warm := false
	isDelta := false
	var prompt string

	if sess != nil {
		sess.mu.Lock()
		if sess.worker != nil && sess.poolKey == poolKey && !sess.worker.dead() && sess.sentMsgs > 0 && sess.sentMsgs < len(messages) {
			w = sess.worker
			warm = true
			isDelta = true
			prompt = buildCLIToolDeltaPrompt(messages[sess.sentMsgs:])
		} else {
			if sess.worker != nil {
				old := sess.worker
				sess.worker = nil
				sess.poolKey = ""
				sess.sentMsgs = 0
				go old.Close()
			}
		}
		sess.mu.Unlock()
	}

	if w == nil {
		var cerr error
		w, warm, cerr = defaultCLIStreamPool.Checkout(p.profile.ID, bin, args, sig)
		if cerr != nil {
			return components.ChatResponse{}, cerr
		}
		prompt = buildCLIToolChatPrompt(messages, tools, opts.System)
		if sess != nil {
			sess.mu.Lock()
			sess.worker = w
			sess.poolKey = poolKey
			sess.sentMsgs = 0
			sess.mu.Unlock()
		}
	}

	start := time.Now()
	raw, err := w.Turn(ctx, prompt, p.timeout)
	retriedCold := false
	if err != nil && warm && !isDelta && ctx.Err() == nil && isRetryableWarmWorkerError(err) {
		prevPID := w.pid()
		if sess != nil {
			sess.mu.Lock()
			if sess.worker == w {
				sess.worker = nil
				sess.poolKey = ""
				sess.sentMsgs = 0
			}
			sess.mu.Unlock()
		}
		w.Close()
		log.Printf("[llm/cli_stream] retrying tool chat with fresh cold worker after warm worker error profile=%s bin=%s prev_pid=%d err=%v",
			p.profile.Name, bin, prevPID, err)
		if fresh, serr := spawnStreamWorker(p.profile.ID, poolKey, bin, args); serr == nil {
			w = fresh
			warm = false
			retriedCold = true
			if sess != nil {
				sess.mu.Lock()
				sess.worker = fresh
				sess.poolKey = poolKey
				sess.sentMsgs = 0
				sess.mu.Unlock()
			}
			raw, err = w.Turn(ctx, prompt, p.timeout)
		}
	}
	elapsedMS := time.Since(start).Milliseconds()
	if err != nil {
		if sess != nil {
			sess.mu.Lock()
			if sess.worker == w {
				sess.worker = nil
				sess.poolKey = ""
				sess.sentMsgs = 0
			}
			sess.mu.Unlock()
		}
		w.Close()
		return components.ChatResponse{}, err
	}
	if sess == nil {
		w.Close()
	} else {
		sess.mu.Lock()
		if sess.worker == w {
			sess.sentMsgs = len(messages)
		}
		sess.mu.Unlock()
	}

	resp := parseCLIToolChatResponse(raw, tools)
	log.Printf(
		"[llm/cli_command/stream_json] profile=%s model=%s warm=%v retried_cold=%v delta=%v prompt_bytes=%d elapsed_ms=%d finish_reason=%q tool_calls=%d content_bytes=%d",
		p.profile.Name,
		model,
		warm,
		retriedCold,
		isDelta,
		len(prompt),
		elapsedMS,
		resp.FinishReason,
		len(resp.ToolCalls),
		len(resp.Content),
	)
	return resp, nil
}

func buildCLIToolChatPrompt(messages []components.ChatMessage, tools []components.ToolDefinition, extraSystem string) string {
	var b strings.Builder

	var sysParts []string
	if s := strings.TrimSpace(extraSystem); s != "" {
		sysParts = append(sysParts, s)
	}
	for _, m := range messages {
		if strings.EqualFold(strings.TrimSpace(m.Role), "system") {
			if c := strings.TrimSpace(m.Content); c != "" {
				sysParts = append(sysParts, c)
			}
		}
	}
	if len(sysParts) > 0 {
		b.WriteString("# 系统指令\n")
		b.WriteString(strings.Join(sysParts, "\n\n"))
		b.WriteString("\n\n")
	}

	if len(tools) > 0 {
		b.WriteString("# 工具调用协议（严格遵守）\n")
		b.WriteString("你正在作为 Lagrangian 机器人的推理大脑运行。严禁自行调用你所在 CLI 的任何本地文件、终端或联网工具，只允许通过下方 JSON 协议请求 Lagrangian 执行工具，或直接返回最终答复。\n")
		b.WriteString("请仅输出**单个合法 JSON 对象**（不要输出多余解释）：\n")
		b.WriteString("1. 当需要调用一个或多个工具时，输出：\n")
		b.WriteString(`{"tool_calls":[{"name":"工具名","arguments":{...}}]}` + "\n")
		b.WriteString("2. 当信息已足够、可以直接回复用户时，输出：\n")
		b.WriteString(`{"content":"给用户的最终 Markdown 回复"}` + "\n\n")
		b.WriteString("## 可用工具列表（`*` 为必填参数，`[a|b]` 为枚举值）\n")
		b.WriteString(formatCompactCLITools(tools))
		b.WriteString("\n")
	}

	b.WriteString("# 对话与工具执行记录\n")
	for _, m := range messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "system" {
			continue
		}
		switch role {
		case "user":
			b.WriteString("[USER]\n")
			b.WriteString(strings.TrimSpace(m.Content))
			b.WriteString("\n\n")
		case "assistant":
			b.WriteString("[ASSISTANT]\n")
			if c := strings.TrimSpace(m.Content); c != "" {
				b.WriteString(c)
				b.WriteString("\n")
			}
			if len(m.ToolCalls) > 0 {
				if rawCalls, err := json.Marshal(m.ToolCalls); err == nil {
					b.WriteString("tool_calls: ")
					b.Write(rawCalls)
					b.WriteString("\n")
				}
			}
			b.WriteString("\n")
		case "tool":
			name := strings.TrimSpace(m.ToolName)
			if name == "" {
				name = "unknown_tool"
			}
			b.WriteString(fmt.Sprintf("[TOOL_RESULT name=%s call_id=%s]\n", name, strings.TrimSpace(m.ToolCallID)))
			b.WriteString(strings.TrimSpace(m.Content))
			b.WriteString("\n\n")
		default:
			if c := strings.TrimSpace(m.Content); c != "" {
				b.WriteString("[" + strings.ToUpper(role) + "]\n")
				b.WriteString(c)
				b.WriteString("\n\n")
			}
		}
	}

	if len(tools) > 0 {
		b.WriteString("请根据以上记录输出下一步的单个 JSON 对象：")
	}
	return b.String()
}

// formatCompactCLITools 将 JSON Schema 形式的工具定义压缩为单行紧凑清单（体积缩减约 80%），
// 完整保留工具名、参数名、必填星标（*）与枚举值（[a|b]），以降低 CLI 模式下的提示词开销。
func formatCompactCLITools(tools []components.ToolDefinition) string {
	var b strings.Builder
	for _, t := range tools {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			continue
		}
		reqSet := map[string]bool{}
		if reqRaw, ok := t.Parameters["required"]; ok {
			switch rv := reqRaw.(type) {
			case []string:
				for _, r := range rv {
					reqSet[r] = true
				}
			case []any:
				for _, r := range rv {
					if s, ok := r.(string); ok {
						reqSet[s] = true
					}
				}
			}
		}
		var reqParams, optParams []string
		if props, ok := t.Parameters["properties"].(map[string]any); ok && len(props) > 0 {
			keys := make([]string, 0, len(props))
			for k := range props {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				token := k
				if reqSet[k] {
					token += "*"
				}
				if pmap, ok := props[k].(map[string]any); ok {
					if enumStr := formatToolParamEnum(pmap["enum"]); enumStr != "" {
						token += "[" + enumStr + "]"
					}
				}
				if reqSet[k] {
					reqParams = append(reqParams, token)
				} else {
					optParams = append(optParams, token)
				}
			}
		}
		allParams := append(reqParams, optParams...)
		desc := strings.TrimSpace(t.Description)
		if runes := []rune(desc); len(runes) > 96 {
			desc = string(runes[:96]) + "…"
		}
		b.WriteString("- ")
		b.WriteString(name)
		b.WriteByte('(')
		b.WriteString(strings.Join(allParams, ", "))
		b.WriteByte(')')
		if desc != "" {
			b.WriteString(": ")
			b.WriteString(desc)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func formatToolParamEnum(raw any) string {
	if raw == nil {
		return ""
	}
	var vals []string
	switch ev := raw.(type) {
	case []string:
		vals = ev
	case []any:
		for _, item := range ev {
			s := strings.TrimSpace(fmt.Sprint(item))
			if s != "" && s != "<nil>" {
				vals = append(vals, s)
			}
		}
	}
	if len(vals) == 0 {
		return ""
	}
	return strings.Join(vals, "|")
}

type cliToolCallWire struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type cliToolChatEnvelope struct {
	Content          string            `json:"content"`
	Response         string            `json:"response"`
	StructuredOutput json.RawMessage   `json:"structured_output"`
	ToolCalls        []cliToolCallWire `json:"tool_calls"`
	// Shorthand single tool call fields
	Tool      string          `json:"tool"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// parseCLIToolChatResponse 对 CLI 模型输出执行四级容错解析：
//  1. 直接解包标准 JSON 或外层 CLI 信封（如 {"response":"...","structured_output":{...}}）；
//  2. 提取 Markdown 围栏中的 ```json 代码块；
//  3. 截取正文中首尾 {...} 包裹的 JSON 对象；
//  4. 若均不匹配，回退视为模型直接回复的纯文本终态内容。
// 所有解析出的工具名均按当前允许的工具白名单过滤，阻断幻觉工具调用。
func parseCLIToolChatResponse(raw string, tools []components.ToolDefinition) components.ChatResponse {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return components.ChatResponse{FinishReason: "stop"}
	}

	allowed := make(map[string]bool, len(tools))
	for _, t := range tools {
		if n := strings.TrimSpace(t.Name); n != "" {
			allowed[n] = true
		}
	}

	// 1. Unwrap CLI JSON envelopes such as `agy --output-format json` (`{"response":"...","structured_output":{...}}`)
	if resp, ok := tryParseCLIJSONPayload(trimmed, allowed, len(tools) > 0); ok {
		return resp
	}

	// 2. Try fenced ```json ... ``` blocks
	for _, candidate := range extractJSONCodeBlocks(trimmed) {
		if resp, ok := tryParseCLIJSONPayload(candidate, allowed, len(tools) > 0); ok {
			return resp
		}
	}

	// 3. Try outermost {...} JSON object embedded in text
	if start := strings.Index(trimmed, "{"); start >= 0 {
		if end := strings.LastIndex(trimmed, "}"); end > start {
			if resp, ok := tryParseCLIJSONPayload(trimmed[start:end+1], allowed, len(tools) > 0); ok {
				return resp
			}
		}
	}

	// 4. Plain-text fallback when model replied directly without JSON wrapper
	return components.ChatResponse{
		Content:      trimmed,
		FinishReason: "stop",
	}
}

func tryParseCLIJSONPayload(rawJSON string, allowed map[string]bool, hasTools bool) (components.ChatResponse, bool) {
	var env cliToolChatEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(rawJSON)), &env); err != nil {
		return components.ChatResponse{}, false
	}

	// Handle `agy --output-format json` envelope wrapping structured_output or response string
	if len(env.StructuredOutput) > 0 && string(bytes.TrimSpace(env.StructuredOutput)) != "null" {
		if inner, ok := tryParseCLIJSONPayload(string(env.StructuredOutput), allowed, hasTools); ok {
			return inner, true
		}
	}
	if strings.TrimSpace(env.Response) != "" && len(env.ToolCalls) == 0 && strings.TrimSpace(env.Content) == "" && strings.TrimSpace(env.Tool) == "" && strings.TrimSpace(env.Name) == "" {
		respText := strings.TrimSpace(env.Response)
		if inner, ok := tryParseCLIJSONPayload(respText, allowed, hasTools); ok {
			return inner, true
		}
		for _, cand := range extractJSONCodeBlocks(respText) {
			if inner, ok := tryParseCLIJSONPayload(cand, allowed, hasTools); ok {
				return inner, true
			}
		}
		return components.ChatResponse{
			Content:      respText,
			FinishReason: "stop",
		}, true
	}

	var rawCalls []cliToolCallWire
	if len(env.ToolCalls) > 0 {
		rawCalls = env.ToolCalls
	} else if singleName := strings.TrimSpace(firstNonEmptyString(env.Tool, env.Name)); singleName != "" && hasTools {
		rawCalls = []cliToolCallWire{{
			Name:      singleName,
			Arguments: env.Arguments,
		}}
	}

	var parsedCalls []components.ToolCall
	for i, tc := range rawCalls {
		name := strings.TrimSpace(tc.Name)
		if name == "" {
			continue
		}
		if hasTools && len(allowed) > 0 && !allowed[name] {
			continue
		}
		id := strings.TrimSpace(tc.ID)
		if id == "" {
			id = fmt.Sprintf("cli_call_%d", i+1)
		}
		parsedCalls = append(parsedCalls, components.ToolCall{
			ID:        id,
			Name:      name,
			Arguments: normalizeCLIToolArgs(tc.Arguments),
		})
	}
	if len(parsedCalls) > 0 {
		return components.ChatResponse{
			Content:      strings.TrimSpace(env.Content),
			ToolCalls:    parsedCalls,
			FinishReason: "tool_calls",
		}, true
	}
	if content := strings.TrimSpace(env.Content); content != "" {
		return components.ChatResponse{
			Content:      content,
			FinishReason: "stop",
		}, true
	}
	return components.ChatResponse{}, false
}

func normalizeCLIToolArgs(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "{}"
	}
	// If arguments is encoded as a JSON string ("{\"k\":\"v\"}"), unwrap it.
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			s = strings.TrimSpace(s)
			if s == "" {
				return "{}"
			}
			return s
		}
	}
	return string(trimmed)
}

func extractJSONCodeBlocks(text string) []string {
	var blocks []string
	rest := text
	for {
		idx := strings.Index(rest, "```")
		if idx < 0 {
			break
		}
		rest = rest[idx+3:]
		nl := strings.IndexByte(rest, '\n')
		if nl < 0 {
			break
		}
		lang := strings.ToLower(strings.TrimSpace(rest[:nl]))
		rest = rest[nl+1:]
		end := strings.Index(rest, "```")
		if end < 0 {
			break
		}
		body := strings.TrimSpace(rest[:end])
		rest = rest[end+3:]
		if (lang == "" || lang == "json") && strings.HasPrefix(body, "{") {
			blocks = append(blocks, body)
		}
	}
	return blocks
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// splitCommandArgs 按类 Shell 规则切分命令模板，正确处理单双引号包裹的含空格参数，避免直接交给 sh -c 引发注入。
func splitCommandArgs(raw string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	inToken := false
	for _, r := range raw {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case r == ' ' || r == '\t' || r == '\n':
			if inToken {
				out = append(out, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteRune(r)
			inToken = true
		}
	}
	if inToken {
		out = append(out, cur.String())
	}
	return out
}
