// Package agentsource provides privacy-first redaction, path discovery, and
// shared scan options for pluggable AgentSource adapters (Codex, Antigravity).
package agentsource

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type ScanOptions struct {
	BaseDir       string
	MaxThreads    int
	RedactSecrets bool
}

func (o ScanOptions) EffectiveMaxThreads() int {
	if o.MaxThreads <= 0 || o.MaxThreads > 500 {
		return 80
	}
	return o.MaxThreads
}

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

var (
	rePrivateKey   = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reBearer       = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-~+/=]{8,}`)
	reURLCreds     = regexp.MustCompile(`(https?://[^/\s:@]+:)([^/\s@]+)(@)`)
	reTokenPrefix  = regexp.MustCompile(`\b(ghp_[A-Za-z0-9]{12,}|github_pat_[A-Za-z0-9_]{16,}|glpat-[A-Za-z0-9_\-]{12,}|lg_[A-Fa-f0-9]{16,}|sk-[A-Za-z0-9_\-]{16,}|xox[baprs]-[A-Za-z0-9\-]{12,}|AIza[0-9A-Za-z\-_]{20,})\b`)
	reKeyValueSec  = regexp.MustCompile(`(?i)\b(password|passwd|secret|api[_-]?key|access[_-]?token|private[_-]?token|auth[_-]?token)\b(\s*[:=]\s*["']?)([^\s"',;\n\r]{4,})`)
	reMultiSpaces  = regexp.MustCompile(`[ \t]+`)
	reMultiNewline = regexp.MustCompile(`\n{3,}`)
)

// Redact scrubs credentials, tokens, URL passwords, and private keys from text
// before any Agent conversation index or evidence snippet leaves the workstation.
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

// SanitizeSnippet compacts whitespace, applies secret redaction when enabled,
// and truncates to maxRunes so raw transcripts stay on the workstation.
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

func FirstLine(text string) string {
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}
