// Package textutil 提供无外部依赖的通用字符串截断、非空回退及多格式 UTC 时间解析工具。
package textutil

import (
	"strings"
	"time"
)

// TruncateRunes 按 Unicode 字符数（rune）将 s 安全截断至最多 max 字符，超长时追加 "…"；避免破坏多字节中文字符。
func TruncateRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// NonEmpty 返回参数列表中首个去除首尾空白后非空的字符串，全部为空时返回 ""。
func NonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// ParseFlexibleTime 依次兼容 RFC3339Nano、RFC3339、SQL 时间戳与 YYYY-MM-DD 日期格式，并统一归一化为 UTC。
func ParseFlexibleTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// FirstValidTime 返回参数列表中首个可成功解析的 UTC 时间，全部无效时返回零值 time.Time{}。
func FirstValidTime(vals ...string) time.Time {
	for _, raw := range vals {
		if t, ok := ParseFlexibleTime(raw); ok {
			return t
		}
	}
	return time.Time{}
}
