package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func TestWikiHybridSyncOnlineSearchAndGuardedWrite(t *testing.T) {
	ctx := context.Background()
	svc := setupAutoLinkTestService(t)

	type mockPage struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Title   string `json:"title"`
		Excerpt string `json:"excerpt"`
		Space   struct {
			Key  string `json:"key"`
			Name string `json:"name"`
		} `json:"space"`
		Version struct {
			Number int    `json:"number"`
			When   string `json:"when"`
		} `json:"version"`
		Body struct {
			Storage struct {
				Value string `json:"value"`
			} `json:"storage"`
		} `json:"body"`
		Links struct {
			WebUI string `json:"webui"`
		} `json:"_links"`
	}

	var mu sync.Mutex
	pages := map[string]*mockPage{}
	p1 := &mockPage{ID: "1001", Type: "page", Title: "LogHub Architecture"}
	p1.Space.Key = "ENG"
	p1.Space.Name = "Engineering"
	p1.Version.Number = 2
	p1.Version.When = "2026-12-15T01:00:00Z"
	p1.Body.Storage.Value = `<h1>LogHub</h1><p>VictoriaLogs and Elasticsearch unified interface.</p>`
	p1.Links.WebUI = "/pages/viewpage.action?pageId=1001"
	pages["1001"] = p1

	p2 := &mockPage{ID: "1002", Type: "page", Title: "Diagram Page"}
	p2.Space.Key = "ENG"
	p2.Space.Name = "Engineering"
	p2.Version.Number = 4
	p2.Version.When = "2026-12-15T01:00:00Z"
	p2.Body.Storage.Value = `<p>Arch</p><ac:structured-macro ac:name="drawio"></ac:structured-macro>`
	p2.Links.WebUI = "/pages/viewpage.action?pageId=1002"
	pages["1002"] = p2

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "dev" || p != "pass123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/user/current":
			_ = json.NewEncoder(w).Encode(map[string]any{"username": "dev", "displayName": "Dev User", "type": "known"})
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/space":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"id": 1, "key": "ENG", "name": "Engineering", "type": "global"}},
				"size":    1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/content/search":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []*mockPage{pages["1001"]}})
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/content":
			var list []*mockPage
			for _, pg := range pages {
				list = append(list, pg)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": list, "size": len(list)})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/rest/api/content/"):
			id := strings.TrimPrefix(r.URL.Path, "/rest/api/content/")
			if pg, ok := pages[id]; ok {
				_ = json.NewEncoder(w).Encode(pg)
				return
			}
			http.NotFound(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/rest/api/content":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			np := &mockPage{ID: "1003", Type: "page", Title: body["title"].(string)}
			np.Space.Key = "ENG"
			np.Version.Number = 1
			np.Body.Storage.Value = body["body"].(map[string]any)["storage"].(map[string]any)["value"].(string)
			np.Links.WebUI = "/pages/viewpage.action?pageId=1003"
			pages["1003"] = np
			_ = json.NewEncoder(w).Encode(np)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/rest/api/content/"):
			id := strings.TrimPrefix(r.URL.Path, "/rest/api/content/")
			pg := pages[id]
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			pg.Title = body["title"].(string)
			pg.Version.Number = int(body["version"].(map[string]any)["number"].(float64))
			pg.Body.Storage.Value = body["body"].(map[string]any)["storage"].(map[string]any)["value"].(string)
			_ = json.NewEncoder(w).Encode(pg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Create Confluence wiki_provider connection (Basic Auth)
	conn, err := svc.CreateConnection(ctx, CreateConnectionInput{
		Kind:     "wiki_provider",
		Driver:   "confluence",
		Name:     "Team Confluence",
		BaseURL:  srv.URL,
		AuthType: "basic",
		Username: "dev",
		Secret:   "pass123",
	})
	if err != nil {
		t.Fatalf("CreateConnection wiki_provider: %v", err)
	}

	// 2. Mount ENG space as a local synced wiki KnowledgeBase -> enters FTS5 index
	kb, err := svc.CreateKnowledgeBase(ctx, CreateKnowledgeBaseInput{
		Name:       "ENG Wiki",
		SourceType: "wiki",
		Location:   conn.ID,
		Branch:     "ENG",
	})
	if err != nil {
		t.Fatalf("CreateKnowledgeBase wiki: %v", err)
	}
	if kb.LastError != "" || kb.DocCount != 2 {
		t.Fatalf("expected 2 synced wiki docs with no error, got count=%d err=%q", kb.DocCount, kb.LastError)
	}
	hits, err := svc.SearchKnowledge(ctx, "VictoriaLogs", kb.ID, 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("expected FTS5 search hit for synced wiki page, got hits=%+v err=%v", hits, err)
	}

	// 3. Direct KB save/delete on wiki mirror must be blocked
	if _, err := svc.SaveKnowledgeDoc(ctx, kb.ID, hits[0].RelPath, "bad"); err == nil {
		t.Fatalf("expected SaveKnowledgeDoc rejected on wiki KB")
	}
	if err := svc.DeleteKnowledgeDoc(ctx, kb.ID, hits[0].RelPath); err == nil {
		t.Fatalf("expected DeleteKnowledgeDoc rejected on wiki KB")
	}

	// 4. Online CQL search + CreateWikiPage immediately refreshes local wiki KB FTS5
	onlineHits, err := svc.SearchWikiPages(ctx, "", "LogHub", "ENG", 10)
	if err != nil || len(onlineHits) != 1 || onlineHits[0].PageID != "1001" {
		t.Fatalf("SearchWikiPages: hits=%+v err=%v", onlineHits, err)
	}
	created, err := svc.CreateWikiPage(ctx, "", components.WikiCreatePageInput{
		SpaceKey: "ENG",
		Title:    "Release Checklist",
		Content:  "# Checklist\n\nVerify QuantumToken rollout.",
	})
	if err != nil || created.PageID != "1003" {
		t.Fatalf("CreateWikiPage: %+v err=%v", created, err)
	}
	newHits, err := svc.SearchKnowledge(ctx, "QuantumToken", kb.ID, 10)
	if err != nil || len(newHits) != 1 {
		t.Fatalf("expected newly created wiki page immediately searchable in local KB FTS5, got hits=%+v err=%v", newHits, err)
	}

	// 5. Update guards: version conflict rejected, complex macro markdown overwrite rejected, storage format succeeds
	if _, err := svc.UpdateWikiPage(ctx, "", components.WikiUpdatePageInput{
		PageID:          "1002",
		Title:           "Diagram Page",
		Content:         "Plain text",
		ContentFormat:   "markdown",
		ExpectedVersion: 4,
	}); err == nil || !strings.Contains(err.Error(), "drawio") {
		t.Fatalf("expected complex macro guard rejection, got %v", err)
	}
	updated, err := svc.UpdateWikiPage(ctx, "", components.WikiUpdatePageInput{
		PageID:          "1002",
		Title:           "Diagram Page",
		Content:         `<p>Updated Arch</p><ac:structured-macro ac:name="drawio"></ac:structured-macro>`,
		ContentFormat:   "storage",
		ExpectedVersion: 4,
	})
	if err != nil || updated.Version != 5 {
		t.Fatalf("UpdateWikiPage storage: %+v err=%v", updated, err)
	}

	// 6. Link Wiki requirement doc to a task by URL, detect PM version bump on sync,
	// and verify auto-injection into Runner ExtraContext
	task, err := svc.CreateTask(ctx, CreateTaskInput{Title: "LogHub 需求实现", Status: "in_progress"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	wLink, err := svc.LinkRemote(ctx, task.ID, CreateRemoteLinkInput{
		RemoteKind: "wiki_page",
		RemoteKey:  srv.URL + "/pages/viewpage.action?pageId=1001",
	})
	if err != nil {
		t.Fatalf("LinkRemote wiki_page: %v", err)
	}
	if wLink.RemoteKey != "ENG#1001" || wLink.Title != "LogHub Architecture" || wLink.RemoteState != "v2" {
		t.Fatalf("unexpected linked wiki remote: %+v", wLink)
	}

	// Simulate PM editing the Wiki requirement doc to v3
	mu.Lock()
	pages["1001"].Version.Number = 3
	pages["1001"].Body.Storage.Value = `<h1>LogHub</h1><p>PM added new acceptance criterion: zero-downtime failover.</p>`
	mu.Unlock()

	syncRes, err := svc.SyncTaskRemoteLinks(ctx, task.ID, false)
	if err != nil {
		t.Fatalf("SyncTaskRemoteLinks: %v", err)
	}
	if syncRes.WikisUpdated != 1 || len(syncRes.RemoteLinks) != 1 || syncRes.RemoteLinks[0].RemoteState != "v3" {
		t.Fatalf("expected WikisUpdated=1 with v3, got %+v", syncRes)
	}

	extraCtx, _ := svc.buildRunContextAndFiles(ctx, domain.AutoRun{ID: "run-wiki-ctx", TaskID: task.ID}, false)
	if !strings.Contains(extraCtx, "任务关联 Wiki 需求文档") || !strings.Contains(extraCtx, "zero-downtime failover") {
		t.Fatalf("expected linked Wiki doc body auto-injected into Runner extra context, got:\n%s", extraCtx)
	}
}
