package agentclient

import "testing"

func TestBuildInitialSourcesSeparateConfig(t *testing.T) {
	f := false
	tr := true

	// 1. --sources codex only registers Codex with its own name/dir/redact/max
	srcs := BuildInitialSources(Config{
		WorkstationID:   "ws:dev",
		SelectedDrivers: []string{"codex"},
		EnableCodex:     true,
		CodexName:       "Work Codex",
		CodexDir:        "/custom/codex",
		CodexRedact:     &f,
		CodexMaxThreads: 25,
		EnableAnti:      true,
	})
	if len(srcs) != 1 || srcs[0].Driver != "codex" || srcs[0].Name != "Work Codex" || srcs[0].BaseDir != "/custom/codex" || srcs[0].RedactSecrets || srcs[0].MaxThreads != 25 {
		t.Fatalf("unexpected codex-only sources: %+v", srcs)
	}

	// 2. Default (both drivers) respects separate per-driver settings
	both := BuildInitialSources(Config{
		WorkstationID:        "ws:dev",
		EnableCodex:          true,
		CodexName:            "My Codex",
		CodexMaxThreads:      40,
		EnableAnti:           false,
		AntigravityName:      "My AG",
		AntigravityDir:       "/custom/ag",
		AntigravityRedact:    &tr,
		AntigravityMaxThread: 15,
	})
	if len(both) != 2 {
		t.Fatalf("expected 2 sources, got %d", len(both))
	}
	if both[0].Driver != "codex" || !both[0].Enabled || both[0].MaxThreads != 40 {
		t.Fatalf("unexpected codex config: %+v", both[0])
	}
	if both[1].Driver != "antigravity" || both[1].Enabled || both[1].BaseDir != "/custom/ag" || both[1].MaxThreads != 15 {
		t.Fatalf("unexpected antigravity config: %+v", both[1])
	}
}
