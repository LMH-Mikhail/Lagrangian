// Package llm implements pluggable LLMProvider adapters for OpenAI-compatible
// APIs, local/remote Ollama servers, and local CLI command wrappers.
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
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// NewProvider builds an LLMProvider instance from a persisted LLMProfile and
// its decrypted secret (if any).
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

func isEffectivelyEmptyContent(s string) bool {
	cleaned := strings.TrimSpace(strings.Trim(s, "#*-_`> \t\r\n"))
	return len([]rune(cleaned)) < 4
}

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

func (p *cliProvider) Generate(ctx context.Context, prompt string, opts components.GenerateOptions) (string, error) {
	tpl := strings.TrimSpace(p.profile.CommandTemplate)
	if tpl == "" {
		return "", errors.New("cli_command 缺少 command_template")
	}
	fields := splitCommandArgs(tpl)
	if len(fields) == 0 {
		return "", errors.New("command_template 无效")
	}

	fullPrompt := prompt
	if sys := strings.TrimSpace(opts.System); sys != "" {
		fullPrompt = sys + "\n\n" + prompt
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = strings.TrimSpace(p.profile.Model)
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

// splitCommandArgs splits a command template respecting single and double quotes.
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
