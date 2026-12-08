package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestComputeOrbitSectorLayoutStrictHardCap(t *testing.T) {
	snap := domain.OrbitSnapshot{
		Nodes: []domain.OrbitNode{
			{ID: "t1", Ring: 1, Kind: "task", Label: "T1", Status: "in_progress", Meta: map[string]string{"joined_at": "2026-12-01T10:00:00Z"}},
			{ID: "t2", Ring: 1, Kind: "task", Label: "T2", Status: "in_progress", Meta: map[string]string{"joined_at": "2026-12-02T10:00:00Z"}},
			{ID: "t3", Ring: 1, Kind: "task", Label: "T3", Status: "in_review", Meta: map[string]string{"joined_at": "2026-12-03T10:00:00Z"}},
			{ID: "t4", Ring: 1, Kind: "task", Label: "T4", Status: "ready", Meta: map[string]string{"joined_at": "2026-12-04T10:00:00Z"}},
		},
	}
	orbitCfg := config.DefaultOrbitConfig()
	orbitCfg.Sectors["tasks"] = config.OrbitSectorConfig{
		RingCount:      2,
		RingCapacities: []int{1, 2},
		SortOrder:      "newest_first",
		NodeRings:      map[string]int{"t1": 1},
	}

	lay := ComputeOrbitSectorLayout(snap, orbitCfg, "tasks")
	if lay.RingCount != 2 || lay.TotalCapacity != 3 || lay.OnOrbitCount != 3 || lay.OverflowCount != 1 {
		t.Fatalf("unexpected layout counts: %+v", lay)
	}
	if len(lay.Rings[1]) != 1 || lay.Rings[1][0].ID != "t1" || !lay.Rings[1][0].Manual {
		t.Fatalf("expected pinned t1 in ring 1, got %+v", lay.Rings[1])
	}
	if len(lay.Rings[2]) != 2 || lay.Rings[2][0].ID != "t4" || lay.Rings[2][1].ID != "t3" {
		t.Fatalf("expected newest t4, t3 in ring 2, got %+v", lay.Rings[2])
	}
	if len(lay.Overflow) != 1 || lay.Overflow[0].ID != "t2" || lay.Overflow[0].Ring != 0 {
		t.Fatalf("expected oldest t2 in overflow, got %+v", lay.Overflow)
	}
}

func TestBotQueryMergeRequestsFallbackAndOrbitSnapshotLayers(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)

	// Mock GitLab server: search=QADB returns empty (simulating CJK/branch search miss),
	// unfiltered created_by_me returns the QADB MR, assigned_to_me returns another MR.
	glSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v4/user" {
			_ = json.NewEncoder(w).Encode(map[string]any{"username": "dev", "name": "Dev"})
			return
		}
		if r.URL.Path != "/api/v4/merge_requests" {
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			return
		}
		q := r.URL.Query()
		if q.Get("search") != "" {
			_ = json.NewEncoder(w).Encode([]any{})
			return
		}
		switch q.Get("scope") {
		case "created_by_me":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"iid":           4045,
					"title":         "feat: 【QADB-000】支持双存储日志中心",
					"state":         "opened",
					"source_branch": "feat/QADB-000-adb-log-center",
					"target_branch": "master",
					"web_url":       "https://gitlab.example.com/grp/repo/-/merge_requests/4045",
					"references":    map[string]any{"full": "grp/repo!4045"},
				},
			})
		case "assigned_to_me":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"iid":           1001,
					"title":         "fix: unrelated bug",
					"state":         "opened",
					"source_branch": "fix/other",
					"target_branch": "master",
					"web_url":       "https://gitlab.example.com/grp/other/-/merge_requests/1001",
					"references":    map[string]any{"full": "grp/other!1001"},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode([]any{})
		}
	}))
	defer glSrv.Close()

	enabled := true
	if _, err := svc.CreateConnection(ctx, CreateConnectionInput{
		Name:     "TestGL",
		Kind:     "code_host",
		Driver:   "gitlab",
		BaseURL:  glSrv.URL,
		AuthType: "pat",
		Secret:   "pat-token",
		Enabled:  &enabled,
	}); err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}

	botInst := domain.BotInstance{ID: "bot-test", Name: "TestBot"}

	// 1. query_merge_requests with default scope + keyword=QADB must find !4045 via created_by_me local fallback
	rawMR := svc.executeBotTool(ctx, botInst, "u1", false, false, "query_merge_requests", `{"keyword":"QADB"}`)
	var mrOut struct {
		Count         int              `json:"count"`
		MergeRequests []map[string]any `json:"merge_requests"`
	}
	if err := json.Unmarshal([]byte(rawMR), &mrOut); err != nil {
		t.Fatalf("unmarshal mrOut: %v raw=%s", err, rawMR)
	}
	if mrOut.Count != 1 || mrOut.MergeRequests[0]["id"] != "grp/repo!4045" {
		t.Fatalf("expected grp/repo!4045 from fallback matching, got %+v", mrOut)
	}

	// 2. get_orbit_snapshot returns real orbit_layers matching configured OrbitConfig
	t1, err := svc.CreateTask(ctx, CreateTaskInput{Title: "任务A", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	orbitCfg := config.DefaultOrbitConfig()
	orbitCfg.Sectors["tasks"] = config.OrbitSectorConfig{
		RingCount:      3,
		RingCapacities: []int{3, 8, 12},
		SortOrder:      "newest_first",
		NodeRings:      map[string]int{t1.ID: 2},
	}
	if _, err := svc.UpdateSystemConfig(SystemConfigPatch{Orbit: &orbitCfg}); err != nil {
		t.Fatalf("UpdateSystemConfig: %v", err)
	}

	rawOrbit := svc.executeBotTool(ctx, botInst, "u1", false, false, "get_orbit_snapshot", `{"sector":"tasks"}`)
	var orbitOut struct {
		OrbitLayers map[string]OrbitSectorLayout `json:"orbit_layers"`
	}
	if err := json.Unmarshal([]byte(rawOrbit), &orbitOut); err != nil {
		t.Fatalf("unmarshal orbitOut: %v raw=%s", err, rawOrbit)
	}
	tasksLay, ok := orbitOut.OrbitLayers["tasks"]
	if !ok || tasksLay.RingCount != 3 || len(tasksLay.Rings[2]) != 1 || tasksLay.Rings[2][0].ID != t1.ID || !tasksLay.Rings[2][0].Manual {
		t.Fatalf("expected real configured ring 2 pin for %s, got %+v", t1.ID, tasksLay)
	}

	// 3. manage_system_overview update_orbit_layout changes ring 1 capacity to 4 & pins/unpins by label
	rawUpd := svc.executeBotTool(ctx, botInst, "u1", true, false, "manage_system_overview", `{"action":"update_orbit_layout","sector":"tasks","ring_index":1,"ring_capacity":4,"pin_node":"任务A","pin_ring":1}`)
	var updOut struct {
		OK          bool              `json:"ok"`
		OrbitLayout OrbitSectorLayout `json:"orbit_layout"`
	}
	if err := json.Unmarshal([]byte(rawUpd), &updOut); err != nil {
		t.Fatalf("unmarshal updOut: %v raw=%s", err, rawUpd)
	}
	if !updOut.OK || len(updOut.OrbitLayout.RingCapacities) != 3 || updOut.OrbitLayout.RingCapacities[0] != 4 || len(updOut.OrbitLayout.Rings[1]) != 1 || updOut.OrbitLayout.Rings[1][0].ID != t1.ID {
		t.Fatalf("unexpected update_orbit_layout output: %+v raw=%s", updOut, rawUpd)
	}
}
