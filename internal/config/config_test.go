package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/platform/paths"
)

func TestProgressDigestDailyTimesNormalizationAndValidation(t *testing.T) {
	home := t.TempDir()
	layout, err := paths.Resolve(home)
	if err != nil {
		t.Fatalf("paths.Resolve: %v", err)
	}

	// 1. Legacy YAML with only daily_time loads into daily_times seamlessly
	legacyYAML := []byte("version: 1\nprogress_digest:\n  enabled: true\n  auto_draft: false\n  daily_time: \"19:15\"\n")
	cfgPath := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(cfgPath, legacyYAML, 0o600); err != nil {
		t.Fatalf("write legacy yaml: %v", err)
	}
	loaded, exists, err := Load(cfgPath, layout)
	if err != nil || !exists {
		t.Fatalf("Load legacy: exists=%v err=%v", exists, err)
	}
	wantLegacy := []string{"19:15"}
	if !reflect.DeepEqual(loaded.ProgressDigest.DailyTimes, wantLegacy) {
		t.Fatalf("expected DailyTimes=%v, got %v", wantLegacy, loaded.ProgressDigest.DailyTimes)
	}
	if loaded.ProgressDigest.DailyTime != "19:15" || loaded.ProgressDigest.AutoDraft {
		t.Fatalf("unexpected legacy fields: %+v", loaded.ProgressDigest)
	}
	if !loaded.ProgressDigest.MatchesTime("19:15") || loaded.ProgressDigest.MatchesTime("18:30") {
		t.Fatalf("unexpected MatchesTime for legacy config")
	}

	// 2. Multiple daily_times normalize (trim, deduplicate, sort) and sync daily_time
	loaded.ProgressDigest.DailyTimes = []string{" 18:30 ", "12:00", "18:30", "21:45", ""}
	if err := Save(cfgPath, loaded, layout); err != nil {
		t.Fatalf("Save multi daily_times: %v", err)
	}
	reloaded, _, err := Load(cfgPath, layout)
	if err != nil {
		t.Fatalf("Load multi daily_times: %v", err)
	}
	wantMulti := []string{"12:00", "18:30", "21:45"}
	if !reflect.DeepEqual(reloaded.ProgressDigest.DailyTimes, wantMulti) {
		t.Fatalf("expected DailyTimes=%v, got %v", wantMulti, reloaded.ProgressDigest.DailyTimes)
	}
	if reloaded.ProgressDigest.DailyTime != "12:00" {
		t.Fatalf("expected DailyTime synced to first slot 12:00, got %q", reloaded.ProgressDigest.DailyTime)
	}
	for _, tm := range wantMulti {
		if !reloaded.ProgressDigest.MatchesTime(tm) {
			t.Fatalf("expected MatchesTime(%q)=true", tm)
		}
	}
	if reloaded.ProgressDigest.MatchesTime("15:00") {
		t.Fatalf("expected MatchesTime(15:00)=false")
	}

	// 3. Invalid time entry fails Validate
	reloaded.ProgressDigest.DailyTimes = []string{"12:00", "25:99"}
	if err := reloaded.Validate(); err == nil {
		t.Fatalf("expected Validate error for invalid time 25:99")
	}
}
