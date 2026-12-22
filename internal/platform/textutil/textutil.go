package textutil

import (
	"strings"
	"time"
)

// TruncateRunes truncates s to at most max runes, appending "…" if truncated.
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

// NonEmpty returns the first trimmed non-empty string among vals.
func NonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// ParseFlexibleTime parses common RFC3339 / SQL / date timestamp formats.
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

// FirstValidTime returns the first parseable timestamp in UTC, or zero time.
func FirstValidTime(vals ...string) time.Time {
	for _, raw := range vals {
		if t, ok := ParseFlexibleTime(raw); ok {
			return t
		}
	}
	return time.Time{}
}
