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

func TestPausedStatusNormalization(t *testing.T) {
	home := t.TempDir()
	layout, err := paths.Resolve(home)
	if err != nil {
		t.Fatalf("paths.Resolve: %v", err)
	}

	// 1. Default config includes paused category right after blocked
	def := Default(layout)
	if !def.IsPausedStatus("paused") {
		t.Fatalf("expected default config IsPausedStatus(paused)=true")
	}
	if def.IsPausedStatus("in_progress") {
		t.Fatalf("expected IsPausedStatus(in_progress)=false")
	}

	// 2. Legacy 7-status YAML without paused auto-inserts paused right after blocked
	legacyYAML := []byte(`version: 1
workflow:
  task_statuses:
    - key: backlog
      label: 待规划
      category: todo
      color: "#8b949e"
    - key: in_progress
      label: 进行中
      category: active
      color: "#3fb950"
    - key: blocked
      label: 阻塞中
      category: blocked
      color: "#f85149"
    - key: done
      label: 已完成
      category: done
      color: "#a371f7"
`)
	cfgPath := filepath.Join(home, "legacy.yaml")
	if err := os.WriteFile(cfgPath, legacyYAML, 0o600); err != nil {
		t.Fatalf("write legacy yaml: %v", err)
	}
	loaded, exists, err := Load(cfgPath, layout)
	if err != nil || !exists {
		t.Fatalf("Load legacy: exists=%v err=%v", exists, err)
	}
	if !loaded.IsPausedStatus("paused") {
		t.Fatalf("expected legacy config to receive paused status automatically, got %+v", loaded.Workflow.TaskStatuses)
	}
	if len(loaded.Workflow.TaskStatuses) != 5 || loaded.Workflow.TaskStatuses[3].Key != "paused" {
		t.Fatalf("expected paused inserted right after blocked (idx 3), got %+v", loaded.Workflow.TaskStatuses)
	}

	// 3. User-defined custom paused status is preserved without duplicating default paused
	customYAML := []byte(`version: 1
workflow:
  task_statuses:
    - key: doing
      label: Doing
      category: active
      color: "#3fb950"
    - key: on_hold
      label: On Hold
      category: paused
      color: "#94a3b8"
    - key: done
      label: Done
      category: done
      color: "#a371f7"
`)
	customPath := filepath.Join(home, "custom.yaml")
	if err := os.WriteFile(customPath, customYAML, 0o600); err != nil {
		t.Fatalf("write custom yaml: %v", err)
	}
	customLoaded, _, err := Load(customPath, layout)
	if err != nil {
		t.Fatalf("Load custom: %v", err)
	}
	if len(customLoaded.Workflow.TaskStatuses) != 3 {
		t.Fatalf("expected custom paused status preserved without adding duplicate, got %+v", customLoaded.Workflow.TaskStatuses)
	}
	if !customLoaded.IsPausedStatus("on_hold") || customLoaded.HasStatus("paused") {
		t.Fatalf("unexpected custom paused statuses: %+v", customLoaded.Workflow.TaskStatuses)
	}
}

func TestAutoTriageNewTaskPolicyNormalization(t *testing.T) {
	home := t.TempDir()
	layout, err := paths.Resolve(home)
	if err != nil {
		t.Fatalf("paths.Resolve: %v", err)
	}

	// 1. Default policy is notify_confirm and AutoCreateDeliverableTask is false
	def := Default(layout)
	if def.AutoTriage.EffectiveNewTaskPolicy() != "notify_confirm" || def.AutoTriage.AutoCreateDeliverableTask {
		t.Fatalf("unexpected default AutoTriage policy: %+v", def.AutoTriage)
	}

	// 2. Legacy YAML with auto_create_deliverable_task=true and no new_task_policy migrates to notify_confirm
	legacyPath := filepath.Join(home, "legacy_triage.yaml")
	if err := os.WriteFile(legacyPath, []byte("version: 1\nauto_triage:\n  enabled: true\n  auto_create_deliverable_task: true\n"), 0o600); err != nil {
		t.Fatalf("write legacy yaml: %v", err)
	}
	loaded, _, err := Load(legacyPath, layout)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if loaded.AutoTriage.EffectiveNewTaskPolicy() != "notify_confirm" || loaded.AutoTriage.AutoCreateDeliverableTask {
		t.Fatalf("expected legacy config normalized to notify_confirm, got %+v", loaded.AutoTriage)
	}

	// 3. Explicit auto and off policies are preserved and sync AutoCreateDeliverableTask
	loaded.AutoTriage.NewTaskPolicy = "auto"
	if err := Save(legacyPath, loaded, layout); err != nil {
		t.Fatalf("Save auto: %v", err)
	}
	reloadedAuto, _, err := Load(legacyPath, layout)
	if err != nil || reloadedAuto.AutoTriage.EffectiveNewTaskPolicy() != "auto" || !reloadedAuto.AutoTriage.AutoCreateDeliverableTask {
		t.Fatalf("expected auto policy preserved, got %+v err=%v", reloadedAuto.AutoTriage, err)
	}

	reloadedAuto.AutoTriage.NewTaskPolicy = "off"
	if err := Save(legacyPath, reloadedAuto, layout); err != nil {
		t.Fatalf("Save off: %v", err)
	}
	reloadedOff, _, err := Load(legacyPath, layout)
	if err != nil || reloadedOff.AutoTriage.EffectiveNewTaskPolicy() != "off" || reloadedOff.AutoTriage.AutoCreateDeliverableTask {
		t.Fatalf("expected off policy preserved, got %+v err=%v", reloadedOff.AutoTriage, err)
	}
}
