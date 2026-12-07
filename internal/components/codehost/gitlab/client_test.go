package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResolveProjectIdentifierAndListRemoteCommits(t *testing.T) {
	var seenCommitPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v4/projects" && r.URL.Query().Get("search") == "web-app" {
			_ = json.NewEncoder(w).Encode([]Project{
				{ID: 101, Name: "web-app-docs", PathWithNamespace: "acme/web-app-docs"},
				{ID: 102, Name: "web-app", PathWithNamespace: "acme/web-app"},
			})
			return
		}
		if strings.Contains(r.URL.RawPath, "acme%2Fweb-app/repository/commits") || strings.Contains(r.URL.Path, "acme/web-app/repository/commits") {
			seenCommitPaths = append(seenCommitPaths, r.URL.EscapedPath())
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "abc123456789", "title": "fix: test", "author_name": "dev"},
			})
			return
		}
		http.Error(w, `{"message":"404 Project Not Found"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	c := New(Config{ID: "gl-1", Name: "TestGL", BaseURL: srv.URL, AuthType: "pat", Secret: "pat-token"})
	ctx := context.Background()

	// 1. Bare short repo name resolves to acme/web-app
	commits, err := c.ListRemoteCommits(ctx, "web-app", "fix/demo", nil)
	if err != nil || len(commits) != 1 || commits[0].SHA != "abc123456789" {
		t.Fatalf("short repo lookup failed: err=%v commits=%+v", err, commits)
	}

	// 2. Full HTTPS URL with /-/tree/... resolves to acme/web-app
	if got := c.resolveProjectIdentifier(ctx, "https://gitlab.example.com/acme/web-app/-/tree/release-main"); got != "acme/web-app" {
		t.Fatalf("expected acme/web-app from HTTPS URL, got %q", got)
	}

	// 3. SSH URL resolves to acme/web-app
	if got := c.resolveProjectIdentifier(ctx, "git@gitlab.example.com:acme/web-app.git"); got != "acme/web-app" {
		t.Fatalf("expected acme/web-app from SSH URL, got %q", got)
	}
}

func TestQueryBranchesSortSearchAndPagination(t *testing.T) {
	var seenQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.EscapedPath(), "/repository/branches") {
			seenQueries = append(seenQueries, r.URL.RawQuery)
			q := r.URL.Query()
			search := q.Get("search")
			if search == "1466" {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"name": "a-fix/PROJ-1466-old", "commit": map[string]any{"id": "1", "committed_date": "2026-12-01T10:00:00Z"}},
					{"name": "z-fix/PROJ-1466-new", "commit": map[string]any{"id": "2", "committed_date": "2026-12-02T10:00:00Z"}},
				})
				return
			}
			page := q.Get("page")
			if page == "1" {
				items := make([]map[string]any, 0, 100)
				for i := 0; i < 100; i++ {
					items = append(items, map[string]any{
						"name":   fmt.Sprintf("br-p1-%03d", i),
						"commit": map[string]any{"id": "p1", "committed_date": "2026-12-01T00:00:00Z"},
					})
				}
				items[0] = map[string]any{"name": "z-newest", "commit": map[string]any{"id": "z", "committed_date": "2026-12-02T12:00:00Z"}}
				items[1] = map[string]any{"name": "a-older", "commit": map[string]any{"id": "a", "committed_date": "2026-12-01T12:00:00Z"}}
				_ = json.NewEncoder(w).Encode(items)
				return
			}
			if page == "2" {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"name": "m-page2", "commit": map[string]any{"id": "m", "committed_date": "2026-12-02T11:00:00Z"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{})
			return
		}
		http.Error(w, `{"message":"404"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	c := New(Config{ID: "gl-1", Name: "TestGL", BaseURL: srv.URL, AuthType: "pat", Secret: "pat-token"})
	ctx := context.Background()

	// 1. Search with updated_desc puts newer branch first and forwards search & sort=updated_desc
	got, err := c.QueryBranches(ctx, "acme/web-app", BranchQueryOptions{Search: "1466", Sort: "updated_desc", Limit: 20})
	if err != nil {
		t.Fatalf("QueryBranches search failed: %v", err)
	}
	if len(got) != 2 || got[0].Name != "z-fix/PROJ-1466-new" || got[1].Name != "a-fix/PROJ-1466-old" {
		t.Fatalf("expected updated_desc order, got %+v", got)
	}
	if !strings.Contains(seenQueries[0], "search=1466") || !strings.Contains(seenQueries[0], "sort=updated_desc") {
		t.Fatalf("expected search and sort=updated_desc in query, got %q", seenQueries[0])
	}

	// 2. Pagination > 100 fetches page 1 + page 2 and sorts updated_desc across pages
	gotPaged, err := c.QueryBranches(ctx, "acme/web-app", BranchQueryOptions{Sort: "updated_desc", Limit: 150})
	if err != nil {
		t.Fatalf("QueryBranches pagination failed: %v", err)
	}
	if len(gotPaged) != 101 {
		t.Fatalf("expected 101 branches across 2 pages, got %d", len(gotPaged))
	}
	if gotPaged[0].Name != "z-newest" || gotPaged[1].Name != "m-page2" {
		t.Fatalf("expected cross-page updated_desc order [z-newest, m-page2], got [%s, %s]", gotPaged[0].Name, gotPaged[1].Name)
	}

	// 3. name_asc sorts alphabetically (a-fix before z-fix)
	gotAlpha, err := c.QueryBranches(ctx, "acme/web-app", BranchQueryOptions{Search: "1466", Sort: "name_asc", Limit: 20})
	if err != nil {
		t.Fatalf("QueryBranches name_asc failed: %v", err)
	}
	if len(gotAlpha) != 2 || gotAlpha[0].Name != "a-fix/PROJ-1466-old" || gotAlpha[1].Name != "z-fix/PROJ-1466-new" {
		t.Fatalf("expected name_asc order [a-fix, z-fix], got %+v", gotAlpha)
	}
}

func TestListProjectsPaginationAndNonMembershipFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v4/projects" {
			http.Error(w, `{"message":"404"}`, http.StatusNotFound)
			return
		}
		q := r.URL.Query()
		search := q.Get("search")
		membership := q.Get("membership")
		if search == "internal-only" {
			if membership == "true" {
				_ = json.NewEncoder(w).Encode([]Project{})
				return
			}
			_ = json.NewEncoder(w).Encode([]Project{
				{ID: 999, Name: "internal-only", PathWithNamespace: "org/internal-only", DefaultBranch: "main"},
			})
			return
		}
		if q.Get("page") == "1" {
			items := make([]Project, 0, 100)
			for i := 0; i < 100; i++ {
				items = append(items, Project{
					ID:                i + 1,
					Name:              fmt.Sprintf("repo-%03d", i+1),
					PathWithNamespace: fmt.Sprintf("grp/repo-%03d", i+1),
				})
			}
			_ = json.NewEncoder(w).Encode(items)
			return
		}
		if q.Get("page") == "2" {
			_ = json.NewEncoder(w).Encode([]Project{
				{ID: 101, Name: "repo-101", PathWithNamespace: "grp/repo-101"},
				{ID: 102, Name: "repo-102", PathWithNamespace: "grp/repo-102"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode([]Project{})
	}))
	defer srv.Close()

	c := New(Config{ID: "gl-1", Name: "TestGL", BaseURL: srv.URL, AuthType: "pat", Secret: "pat-token"})
	ctx := context.Background()

	// 1. Pagination collects >100 projects across pages
	all, err := c.ListProjects(ctx, "", 500)
	if err != nil {
		t.Fatalf("ListProjects paged failed: %v", err)
	}
	if len(all) != 102 {
		t.Fatalf("expected 102 projects across 2 pages, got %d", len(all))
	}

	// 2. Search falls back without membership=true when membership query returns empty
	hit, err := c.ListProjects(ctx, "internal-only", 500)
	if err != nil {
		t.Fatalf("ListProjects fallback failed: %v", err)
	}
	if len(hit) != 1 || hit[0].PathWithNamespace != "org/internal-only" {
		t.Fatalf("expected org/internal-only from non-membership fallback, got %+v", hit)
	}
}
