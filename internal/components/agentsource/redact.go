// Package agentsource 为可插拔 AgentSource 适配器（Codex、Antigravity 等）提供
// 隐私优先的敏感凭据脱敏、跨平台默认数据目录发现、共享扫描参数与文本摘要清洗能力。
package agentsource

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ScanOptions 控制单次本地 Agent 对话目录扫描的根目录、最大会话数与是否启用敏感信息脱敏。
type ScanOptions struct {
	BaseDir       string
	MaxThreads    int
	RedactSecrets bool
}

// EffectiveMaxThreads 返回生效的最大扫描会话数；非法值或超过 500 上限时统一回退为默认 80。
func (o ScanOptions) EffectiveMaxThreads() int {
	if o.MaxThreads <= 0 || o.MaxThreads > 500 {
		return 80
	}
	return o.MaxThreads
}

// DefaultCodexDir 解析 Codex 本地数据目录：优先读取 CODEX_HOME，否则回退为 ~/.codex。
func DefaultCodexDir() string {
	if env := strings.TrimSpace(os.Getenv("CODEX_HOME")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// DefaultAntigravityDir 解析 Antigravity 本地数据目录：优先读取 ANTIGRAVITY_HOME，否则回退为 ~/.gemini/antigravity。
func DefaultAntigravityDir() string {
	if env := strings.TrimSpace(os.Getenv("ANTIGRAVITY_HOME")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity")
}

// ExpandPath 将配置中的 ~ 前缀路径展开为当前用户的绝对主目录路径。
func ExpandPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "~/") || raw == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if raw == "~" {
				return home
			}
			return filepath.Join(home, raw[2:])
		}
	}
	return raw
}

// 凭据脱敏正则集合：覆盖 PEM 私钥块、Bearer Token、URL 内嵌账密、常见平台 Token 前缀
// （GitHub/GitLab/Slack/API Key 等）以及通用 key=value / key: value 形式的敏感字段。
var (
	rePrivateKey   = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reBearer       = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-~+/=]{8,}`)
	reURLCreds     = regexp.MustCompile(`(https?://[^/\s:@]+:)([^/\s@]+)(@)`)
	reTokenPrefix  = regexp.MustCompile(`\b(ghp_[A-Za-z0-9]{12,}|github_pat_[A-Za-z0-9_]{16,}|glpat-[A-Za-z0-9_\-]{12,}|lg_[A-Fa-f0-9]{16,}|sk-[A-Za-z0-9_\-]{16,}|xox[baprs]-[A-Za-z0-9\-]{12,}|AIza[0-9A-Za-z\-_]{20,})\b`)
	reKeyValueSec  = regexp.MustCompile(`(?i)\b(password|passwd|secret|api[_-]?key|access[_-]?token|private[_-]?token|auth[_-]?token)\b(\s*[:=]\s*["']?)([^\s"',;\n\r]{4,})`)
	reMultiSpaces  = regexp.MustCompile(`[ \t]+`)
	reMultiNewline = regexp.MustCompile(`\n{3,}`)
)

// Redact 在 Agent 对话索引或证据片段离开工作节点前擦除私钥、Bearer Token、URL 凭据与常见密钥，
// 遵循“原始会话留在本机、上报仅留脱敏摘要”的隐私保护约定。
func Redact(text string) string {
	if text == "" {
		return ""
	}
	out := rePrivateKey.ReplaceAllString(text, "[REDACTED_PRIVATE_KEY]")
	out = reURLCreds.ReplaceAllString(out, "${1}[REDACTED]${3}")
	out = reBearer.ReplaceAllString(out, "${1}[REDACTED]")
	out = reTokenPrefix.ReplaceAllString(out, "[REDACTED_TOKEN]")
	out = reKeyValueSec.ReplaceAllString(out, "${1}${2}[REDACTED]")
	return out
}

// SanitizeSnippet 规整换行与多余空白、按需执行敏感凭据脱敏，并按 rune 长度安全截断，
// 避免多字节 UTF-8 字符被截断损坏或将超长原文写入索引库。
func SanitizeSnippet(text string, maxRunes int, redact bool) string {
	s := strings.ReplaceAll(text, "\r\n", "\n")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if redact {
		s = Redact(s)
	}
	s = reMultiSpaces.ReplaceAllString(s, " ")
	s = reMultiNewline.ReplaceAllString(s, "\n\n")
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(r[:maxRunes-1])) + "…"
}

// FirstLine 提取文本中的首个非空行，用于会话缺少显式标题时的回退标题生成。
func FirstLine(text string) string {
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}
