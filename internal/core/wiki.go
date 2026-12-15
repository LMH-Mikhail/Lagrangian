package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/components/knowledge"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

func (s *Service) buildWikiProvider(conn domain.IntegrationConnection) (components.WikiProvider, error) {
	spec, ok := components.GetWikiDriver(conn.Driver)
	if !ok {
		return nil, fmt.Errorf("不支持的 Wiki 驱动 %q", conn.Driver)
	}
	sec, _ := s.resolveSecret(conn.SecretRef)
	if conn.AuthType == "basic" && (strings.TrimSpace(conn.Username) == "" || strings.TrimSpace(sec) == "") {
		return nil, fmt.Errorf("Wiki 连接 %q 缺少 Basic Auth 账号或密码", conn.Name)
	}
	if conn.AuthType == "pat" && strings.TrimSpace(sec) == "" {
		return nil, fmt.Errorf("Wiki 连接 %q 缺少访问令牌", conn.Name)
	}
	return spec.NewClient(components.DriverConfig{
		ID:       conn.ID,
		Name:     conn.Name,
		BaseURL:  conn.BaseURL,
		AuthType: conn.AuthType,
		Username: conn.Username,
		Secret:   sec,
		Options:  conn.Options,
	}), nil
}

func (s *Service) resolveWikiProvider(ctx context.Context, connectionID string) (domain.IntegrationConnection, components.WikiProvider, error) {
	store, _, err := s.requireStore()
	if err != nil {
		return domain.IntegrationConnection{}, nil, err
	}
	cid := strings.TrimSpace(connectionID)
	var conn domain.IntegrationConnection
	if cid != "" {
		c, err := store.GetConnection(ctx, cid)
		if err != nil {
			return domain.IntegrationConnection{}, nil, err
		}
		if c.Kind != "wiki_provider" {
			return domain.IntegrationConnection{}, nil, fmt.Errorf("%w: 连接 %q 不是 Wiki 类型", ErrValidation, c.Name)
		}
		conn = c
	} else {
		conns, err := store.ListConnections(ctx, "wiki_provider")
		if err != nil {
			return domain.IntegrationConnection{}, nil, err
		}
		for _, c := range conns {
			if c.Enabled {
				conn = c
				break
			}
		}
		if conn.ID == "" {
			return domain.IntegrationConnection{}, nil, fmt.Errorf("%w: 尚未配置启用的 Wiki 连接", ErrValidation)
		}
	}
	wp, err := s.buildWikiProvider(conn)
	if err != nil {
		return domain.IntegrationConnection{}, nil, err
	}
	return conn, wp, nil
}

func (s *Service) ListWikiSpaces(ctx context.Context, connectionID string, limit int) ([]components.WikiSpace, error) {
	_, wp, err := s.resolveWikiProvider(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	return wp.ListSpaces(ctx, limit)
}

func (s *Service) SearchWikiPages(ctx context.Context, connectionID, query, spaceKey string, limit int) ([]components.WikiPageSummary, error) {
	_, wp, err := s.resolveWikiProvider(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	return wp.SearchPages(ctx, query, spaceKey, limit)
}

func (s *Service) GetWikiPage(ctx context.Context, connectionID, pageIDOrURL string) (components.WikiPage, error) {
	_, wp, err := s.resolveWikiProvider(ctx, connectionID)
	if err != nil {
		return components.WikiPage{}, err
	}
	return wp.GetPage(ctx, pageIDOrURL)
}

func (s *Service) CreateWikiPage(ctx context.Context, connectionID string, in components.WikiCreatePageInput) (components.WikiPage, error) {
	conn, wp, err := s.resolveWikiProvider(ctx, connectionID)
	if err != nil {
		return components.WikiPage{}, err
	}
	created, err := wp.CreatePage(ctx, in)
	if err != nil {
		return components.WikiPage{}, err
	}
	s.refreshMatchingWikiKBMirrors(ctx, conn.ID, created)
	return created, nil
}

func (s *Service) UpdateWikiPage(ctx context.Context, connectionID string, in components.WikiUpdatePageInput) (components.WikiPage, error) {
	conn, wp, err := s.resolveWikiProvider(ctx, connectionID)
	if err != nil {
		return components.WikiPage{}, err
	}
	updated, err := wp.UpdatePage(ctx, in)
	if err != nil {
		return components.WikiPage{}, err
	}
	s.refreshMatchingWikiKBMirrors(ctx, conn.ID, updated)
	return updated, nil
}

// parseWikiKBSpec parses KnowledgeBase.Branch for source_type="wiki".
// Supported formats:
//   - "SPACE"            -> spaceKey="SPACE", rootPageID=""
//   - "SPACE:123456"     -> spaceKey="SPACE", rootPageID="123456"
//   - ":123456" / "1234" -> rootPageID="123456" (subtree without explicit space)
func parseWikiKBSpec(spec string) (spaceKey, rootPageID string) {
	raw := strings.TrimSpace(spec)
	if raw == "" {
		return "", ""
	}
	if idx := strings.IndexByte(raw, ':'); idx >= 0 {
		return strings.TrimSpace(raw[:idx]), strings.TrimSpace(raw[idx+1:])
	}
	allDigits := true
	for _, r := range raw {
		if r < '0' || r > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return "", raw
	}
	return raw, ""
}

// extractWikiPageRef extracts the numeric page ID from a RemoteKey like
// "SPACE#12345" or falls back to WebURL / raw RemoteKey.
func extractWikiPageRef(remoteKey, webURL string) string {
	rk := strings.TrimSpace(remoteKey)
	if idx := strings.LastIndexByte(rk, '#'); idx >= 0 && idx+1 < len(rk) {
		return strings.TrimSpace(rk[idx+1:])
	}
	if rk != "" {
		return rk
	}
	return strings.TrimSpace(webURL)
}

func (s *Service) syncWikiKnowledgeBase(ctx context.Context, kb domain.KnowledgeBase) (string, error) {
	conn, wp, err := s.resolveWikiProvider(ctx, kb.Location)
	if err != nil {
		return "", err
	}
	spaceKey, rootPageID := parseWikiKBSpec(kb.Branch)
	pages, err := wp.ListSpacePages(ctx, spaceKey, rootPageID, 500)
	if err != nil {
		return "", err
	}
	mirrorDir := knowledge.RootDir(kb)
	if strings.TrimSpace(mirrorDir) == "" {
		return "", fmt.Errorf("Wiki 知识库缺少镜像目录")
	}
	if err := os.MkdirAll(mirrorDir, 0o755); err != nil {
		return "", fmt.Errorf("创建 Wiki 镜像目录失败: %w", err)
	}

	// Build deterministic relative paths and keep track of active files so deleted/moved remote pages are pruned.
	usedPaths := map[string]bool{}
	writtenPaths := map[string]bool{}
	for _, p := range pages {
		rel := buildWikiPageRelPath(p, usedPaths)
		usedPaths[rel] = true
		writtenPaths[rel] = true
		full := filepath.Join(mirrorDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return "", err
		}
		md := renderWikiMirrorMarkdown(conn.ID, p)
		if err := os.WriteFile(full, []byte(md), 0o644); err != nil {
			return "", err
		}
	}

	// Prune stale .md files from previous syncs
	_ = filepath.WalkDir(mirrorDir, func(path string, d os.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			return nil
		}
		rel, err := filepath.Rel(mirrorDir, path)
		if err != nil {
			return nil
		}
		if !writtenPaths[filepath.ToSlash(rel)] {
			_ = os.Remove(path)
		}
		return nil
	})

	return fmt.Sprintf("%d pages", len(pages)), nil
}

// refreshMatchingWikiKBMirrors incrementally writes an updated/created Wiki page
// into any local wiki KnowledgeBase matching its connection and space, keeping
// local FTS5 search and reader immediately up to date without waiting for a full sync.
func (s *Service) refreshMatchingWikiKBMirrors(ctx context.Context, connID string, p components.WikiPage) {
	store, _, err := s.requireStore()
	if err != nil {
		return
	}
	kbs, err := store.ListKnowledgeBases(ctx)
	if err != nil {
		return
	}
	for _, kb := range kbs {
		if kb.SourceType != "wiki" || kb.Location != connID {
			continue
		}
		spaceKey, rootPageID := parseWikiKBSpec(kb.Branch)
		if spaceKey != "" && !strings.EqualFold(spaceKey, p.SpaceKey) {
			continue
		}
		if rootPageID != "" && p.PageID != rootPageID && p.ParentID != rootPageID {
			// For subtree KBs, only refresh if page already exists in mirror or is direct child/root
			mirrorDir := knowledge.RootDir(kb)
			if existingRel := findMirroredWikiPageRel(mirrorDir, p.PageID); existingRel == "" {
				continue
			}
		}
		mirrorDir := knowledge.RootDir(kb)
		if mirrorDir == "" {
			continue
		}
		rel := findMirroredWikiPageRel(mirrorDir, p.PageID)
		if rel == "" {
			rel = buildWikiPageRelPath(p, map[string]bool{})
		}
		full := filepath.Join(mirrorDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			continue
		}
		md := renderWikiMirrorMarkdown(connID, p)
		if err := os.WriteFile(full, []byte(md), 0o644); err != nil {
			continue
		}
		if docs, serr := knowledge.ScanDocs(kb.ID, mirrorDir); serr == nil {
			_ = store.ReplaceKnowledgeDocs(ctx, kb.ID, docs)
			_ = store.UpdateKnowledgeBaseSync(ctx, kb.ID, fmt.Sprintf("%d pages", len(docs)), time.Now().UTC().Format(time.RFC3339), "")
		}
	}
}

func findMirroredWikiPageRel(mirrorDir, pageID string) string {
	marker := "wiki_page_id: " + strings.TrimSpace(pageID)
	var found string
	_ = filepath.WalkDir(mirrorDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || found != "" {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		head := string(raw)
		if len(head) > 600 {
			head = head[:600]
		}
		if strings.Contains(head, marker+"\n") || strings.Contains(head, `wiki_page_id: "`+strings.TrimSpace(pageID)+`"`) {
			if rel, rerr := filepath.Rel(mirrorDir, path); rerr == nil {
				found = filepath.ToSlash(rel)
			}
		}
		return nil
	})
	return found
}

func sanitizeWikiPathSegment(raw string) string {
	s := strings.TrimSpace(raw)
	repl := strings.NewReplacer(
		"/", "-",
		"\\", "-",
		":", "-",
		"*", "-",
		"?", "",
		`"`, "",
		"<", "",
		">", "",
		"|", "-",
		"\n", " ",
		"\r", " ",
	)
	s = strings.TrimSpace(repl.Replace(s))
	s = strings.Trim(s, ". ")
	if s == "" {
		return "untitled"
	}
	runes := []rune(s)
	if len(runes) > 64 {
		s = strings.TrimSpace(string(runes[:64]))
	}
	return s
}

func buildWikiPageRelPath(p components.WikiPage, used map[string]bool) string {
	parts := make([]string, 0, len(p.AncestorTitles)+1)
	// Keep at most 3 ancestor levels so directory paths stay clean and readable
	ancs := p.AncestorTitles
	if len(ancs) > 3 {
		ancs = ancs[len(ancs)-3:]
	}
	for _, a := range ancs {
		parts = append(parts, sanitizeWikiPathSegment(a))
	}
	base := sanitizeWikiPathSegment(p.Title)
	rel := strings.Join(append(parts, base+".md"), "/")
	if !used[rel] {
		return rel
	}
	return strings.Join(append(parts, fmt.Sprintf("%s-%s.md", base, sanitizeWikiPathSegment(p.PageID))), "/")
}

func yamlQuoteScalar(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", " ", "\r", "")
	return `"` + r.Replace(strings.TrimSpace(s)) + `"`
}

func renderWikiMirrorMarkdown(connID string, p components.WikiPage) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("title: " + yamlQuoteScalar(p.Title) + "\n")
	b.WriteString("wiki_connection_id: " + yamlQuoteScalar(connID) + "\n")
	b.WriteString("wiki_space: " + yamlQuoteScalar(p.SpaceKey) + "\n")
	b.WriteString("wiki_page_id: " + yamlQuoteScalar(p.PageID) + "\n")
	b.WriteString(fmt.Sprintf("wiki_version: %d\n", p.Version))
	if p.WebURL != "" {
		b.WriteString("wiki_url: " + yamlQuoteScalar(p.WebURL) + "\n")
	}
	if p.UpdatedAt != "" {
		b.WriteString("wiki_updated_at: " + yamlQuoteScalar(p.UpdatedAt) + "\n")
	}
	if p.UpdatedBy != "" {
		b.WriteString("wiki_updated_by: " + yamlQuoteScalar(p.UpdatedBy) + "\n")
	}
	if p.HasComplexMacros {
		b.WriteString("wiki_has_complex_macros: true\n")
		b.WriteString("wiki_complex_macros: " + yamlQuoteScalar(strings.Join(p.ComplexMacros, ", ")) + "\n")
	}
	b.WriteString("---\n\n")
	b.WriteString("# " + strings.TrimSpace(p.Title) + "\n\n")
	if strings.TrimSpace(p.Markdown) != "" {
		b.WriteString(strings.TrimSpace(p.Markdown) + "\n")
	}
	return b.String()
}
