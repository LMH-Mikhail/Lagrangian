package confluence

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/components"
)

func TestConverterStorageToMarkdownAndMacroDetection(t *testing.T) {
	simpleStorage := `<h1>架构设计</h1><p>核心要点包含 <strong>高可用</strong> 与 <code>多存储</code>。</p><ul><li>条目 A</li><li>条目 B</li></ul><table><thead><tr><th>方案</th><th>结论</th></tr></thead><tbody><tr><td>VLog</td><td>推荐</td></tr></tbody></table><ac:structured-macro ac:name="code"><ac:parameter ac:name="language">go</ac:parameter><ac:plain-text-body><![CDATA[func main() {}]]></ac:plain-text-body></ac:structured-macro>`
	md, hasComplex, macros := StorageToMarkdown(simpleStorage)
	if hasComplex || len(macros) != 0 {
		t.Fatalf("expected simple storage with code macro not to flag complex macros, got hasComplex=%v macros=%v", hasComplex, macros)
	}
	for _, want := range []string{"# 架构设计", "**高可用**", "`多存储`", "- 条目 A", "| 方案 | 结论 |", "```go", "func main() {}"} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected markdown to contain %q, got:\n%s", want, md)
		}
	}

	complexStorage := `<p>说明</p><ac:structured-macro ac:name="drawio"><ac:parameter ac:name="diagramName">arch.drawio</ac:parameter></ac:structured-macro><ac:structured-macro ac:name="jira"><ac:parameter ac:name="key">PROJ-1</ac:parameter></ac:structured-macro>`
	md2, hasComplex2, macros2 := StorageToMarkdown(complexStorage)
	if !hasComplex2 || len(macros2) != 2 || macros2[0] != "drawio" || macros2[1] != "jira" {
		t.Fatalf("expected drawio & jira macros detected, got hasComplex=%v macros=%v", hasComplex2, macros2)
	}
	if !strings.Contains(md2, "drawio") {
		t.Fatalf("expected macro placeholder in markdown, got:\n%s", md2)
	}
}

func TestConverterMarkdownToStorage(t *testing.T) {
	md := "# 标题\n\n正文包含 **加粗** 与 `code` 以及 [链接](https://example.com)。\n\n- 项 1\n- 项 2\n\n| 列1 | 列2 |\n| --- | --- |\n| A | B |\n\n```sql\nSELECT 1;\n```\n"
	storage := MarkdownToStorage(md)
	for _, want := range []string{
		"<h1>标题</h1>",
		"<strong>加粗</strong>",
		"<code>code</code>",
		`<a href="https://example.com">链接</a>`,
		"<ul><li>项 1</li><li>项 2</li></ul>",
		"<table><thead><tr><th>列1</th><th>列2</th></tr></thead><tbody><tr><td>A</td><td>B</td></tr></tbody></table>",
		`<ac:structured-macro ac:name="code"><ac:parameter ac:name="language">sql</ac:parameter><ac:plain-text-body><![CDATA[SELECT 1;]]></ac:plain-text-body></ac:structured-macro>`,
	} {
		if !strings.Contains(storage, want) {
			t.Fatalf("expected storage to contain %q, got:\n%s", want, storage)
		}
	}
}

func TestConfluenceClientReadCreateUpdateAndGuards(t *testing.T) {
	pages := map[string]*confluenceContent{
		"100": {
			ID:    "100",
			Type:  "page",
			Title: "Plain Page",
		},
		"200": {
			ID:    "200",
			Type:  "page",
			Title: "Macro Page",
		},
	}
	pages["100"].Space.Key = "ENG"
	pages["100"].Space.Name = "Engineering"
	pages["100"].Version.Number = 3
	pages["100"].Body.Storage.Value = "<p>Hello v3</p>"
	pages["100"].Links.WebUI = "/display/ENG/Plain+Page"

	pages["200"].Space.Key = "ENG"
	pages["200"].Space.Name = "Engineering"
	pages["200"].Version.Number = 5
	pages["200"].Body.Storage.Value = `<p>Diagram</p><ac:structured-macro ac:name="drawio"></ac:structured-macro>`
	pages["200"].Links.WebUI = "/pages/viewpage.action?pageId=200"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "alice" || pass != "secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/user/current":
			_ = json.NewEncoder(w).Encode(map[string]any{"username": "alice", "displayName": "Alice", "type": "known"})
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/space":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"id": 1, "key": "ENG", "name": "Engineering", "type": "global", "_links": map[string]string{"webui": "/display/ENG"}}},
				"size":    1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/content/search":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{pages["100"]}})
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/content":
			if r.URL.Query().Get("title") == "Plain Page" {
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{pages["100"]}, "size": 1})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{pages["100"], pages["200"]}, "size": 2})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/rest/api/content/"):
			id := strings.TrimPrefix(r.URL.Path, "/rest/api/content/")
			if p, exists := pages[id]; exists {
				_ = json.NewEncoder(w).Encode(p)
				return
			}
			http.NotFound(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/rest/api/content":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			np := &confluenceContent{ID: "300", Type: "page", Title: body["title"].(string)}
			np.Space.Key = "ENG"
			np.Version.Number = 1
			np.Body.Storage.Value = body["body"].(map[string]any)["storage"].(map[string]any)["value"].(string)
			np.Links.WebUI = "/pages/viewpage.action?pageId=300"
			pages["300"] = np
			_ = json.NewEncoder(w).Encode(np)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/rest/api/content/"):
			id := strings.TrimPrefix(r.URL.Path, "/rest/api/content/")
			p := pages[id]
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			p.Title = body["title"].(string)
			p.Version.Number = int(body["version"].(map[string]any)["number"].(float64))
			p.Body.Storage.Value = body["body"].(map[string]any)["storage"].(map[string]any)["value"].(string)
			_ = json.NewEncoder(w).Encode(p)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := New(components.DriverConfig{
		ID:       "conn-wiki-1",
		Name:     "TeamWiki",
		BaseURL:  srv.URL,
		AuthType: "basic",
		Username: "alice",
		Secret:   "secret",
	})
	ctx := context.Background()

	ident, err := client.TestConnection(ctx)
	if err != nil || !strings.Contains(ident, "Alice") {
		t.Fatalf("TestConnection: ident=%q err=%v", ident, err)
	}
	spaces, err := client.ListSpaces(ctx, 10)
	if err != nil || len(spaces) != 1 || spaces[0].Key != "ENG" {
		t.Fatalf("ListSpaces: %+v err=%v", spaces, err)
	}
	hits, err := client.SearchPages(ctx, "Plain", "ENG", 10)
	if err != nil || len(hits) != 1 || hits[0].PageID != "100" {
		t.Fatalf("SearchPages: %+v err=%v", hits, err)
	}
	// Resolve by /display/ URL
	pByURL, err := client.GetPage(ctx, srv.URL+"/display/ENG/Plain+Page")
	if err != nil || pByURL.PageID != "100" || pByURL.Version != 3 {
		t.Fatalf("GetPage by display URL: %+v err=%v", pByURL, err)
	}
	// CreatePage with Markdown
	created, err := client.CreatePage(ctx, components.WikiCreatePageInput{
		SpaceKey:     "ENG",
		ParentPageID: "100",
		Title:        "New Doc",
		Content:      "# Heading\n\nBody text",
	})
	if err != nil || created.PageID != "300" || !strings.Contains(created.RawStorage, "<h1>Heading</h1>") {
		t.Fatalf("CreatePage: %+v err=%v", created, err)
	}
	// Optimistic lock mismatch rejected
	if _, err := client.UpdatePage(ctx, components.WikiUpdatePageInput{
		PageID:          "100",
		Title:           "Plain Page",
		Content:         "Updated",
		ExpectedVersion: 2,
	}); err == nil || !strings.Contains(err.Error(), "版本冲突") {
		t.Fatalf("expected version conflict error, got %v", err)
	}
	// Complex macro page rejected for Markdown overwrite unless forced
	if _, err := client.UpdatePage(ctx, components.WikiUpdatePageInput{
		PageID:          "200",
		Title:           "Macro Page",
		Content:         "Plain md",
		ContentFormat:   "markdown",
		ExpectedVersion: 5,
	}); err == nil || !strings.Contains(err.Error(), "drawio") {
		t.Fatalf("expected macro guard error mentioning drawio, got %v", err)
	}
	// Complex macro page succeeds cleanly with storage format
	updatedMacro, err := client.UpdatePage(ctx, components.WikiUpdatePageInput{
		PageID:          "200",
		Title:           "Macro Page",
		Content:         `<p>Updated Diagram</p><ac:structured-macro ac:name="drawio"></ac:structured-macro>`,
		ContentFormat:   "storage",
		ExpectedVersion: 5,
	})
	if err != nil || updatedMacro.Version != 6 || !updatedMacro.HasComplexMacros {
		t.Fatalf("UpdatePage storage: %+v err=%v", updatedMacro, err)
	}
}
