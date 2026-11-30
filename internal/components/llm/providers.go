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
	maxTokens := opts.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.profile.MaxTokens
	}
	if maxTokens <= 0 {
		maxTokens = 2048
	}

	msgs := make([]map[string]string, 0, 2)
	if sys := strings.TrimSpace(opts.System); sys != "" {
		msgs = append(msgs, map[string]string{"role": "system", "content": sys})
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": prompt})

	bodyBytes, err := json.Marshal(map[string]any{
		"model":       model,
		"messages":    msgs,
		"temperature": temp,
		"max_tokens":  maxTokens,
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
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("OpenAI 兼容接口返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var decoded struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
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
	return strings.TrimSpace(decoded.Choices[0].Message.Content), nil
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
