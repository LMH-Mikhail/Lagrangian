// 文件职责：基于知识库已索引文档构建文档间引用关系图谱（KnowledgeGraph）。
//
// 链接提取与解析约定：
//   - 解析前先剥离围栏代码块（```）与行内代码（`...`），避免示例代码中的方括号/链接语法产生误报边；
//   - 同时支持 Obsidian 风格 [[WikiLink]]（含别名 [[target|alias]] / [[target\|alias]] 与锚点 #section）
//     及相对路径 Markdown 链接（忽略 http/https/mailto/纯锚点外部链接）；
//   - 目标文档解析按“全路径精确匹配 -> 去扩展名匹配 -> 相对当前文档目录解析 -> 文件名 stem 最短路径匹配
//     （同顶层分组优先）”四级回退，兼容 Obsidian 最短路径 WikiLink 语义。
package knowledge

import (
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

var (
	wikiLinkRe = regexp.MustCompile(`\[\[([^\[\]\r\n]+)\]\]`)
	mdLinkRe   = regexp.MustCompile(`\[[^\[\]\r\n]*\]\(([^()\r\n]+)\)`)
	fenceRe    = regexp.MustCompile("(?m)^\\s*```")
	inlineCode = regexp.MustCompile("`[^`\r\n]+`")
)

// BuildGraph 扫描单个知识库内全部文档，提取内部引用关系并生成节点入度/出度及顶层目录分组信息，
// 供前端知识图谱视图渲染。自引用与重复有向边会自动去重。
func BuildGraph(kb domain.KnowledgeBase, docs []storage.IndexedDoc) domain.KnowledgeGraph {
	// Lookup indexes for Obsidian-compatible link resolution
	exactPath := make(map[string]string, len(docs))
	noExtPath := make(map[string]string, len(docs))
	byStem := make(map[string][]string, len(docs))

	for _, item := range docs {
		rel := strings.TrimSpace(item.Doc.RelPath)
		if rel == "" {
			continue
		}
		low := strings.ToLower(rel)
		exactPath[low] = rel
		noExt := strings.ToLower(stripDocExt(rel))
		noExtPath[noExt] = rel
		stem := strings.ToLower(stripDocExt(path.Base(rel)))
		byStem[stem] = append(byStem[stem], rel)
	}

	resolveTarget := func(sourceRel, rawTarget string) string {
		t := strings.TrimSpace(rawTarget)
		if t == "" {
			return ""
		}
		// 剥离 Obsidian 别名（支持表格内转义写法 \| 与普通 |）以及标题/块级锚点 #section。
		if idx := strings.Index(t, `\|`); idx >= 0 {
			t = t[:idx]
		} else if idx := strings.Index(t, "|"); idx >= 0 {
			t = t[:idx]
		}
		// Strip heading / block anchor: target#section
		if idx := strings.Index(t, "#"); idx >= 0 {
			t = t[:idx]
		}
		t = strings.TrimSpace(t)
		t = strings.TrimPrefix(t, "./")
		t = strings.TrimPrefix(t, "/")
		if t == "" {
			return ""
		}
		low := strings.ToLower(t)
		lowNoExt := strings.ToLower(stripDocExt(t))

		if hit, ok := exactPath[low]; ok {
			return hit
		}
		if hit, ok := noExtPath[lowNoExt]; ok {
			return hit
		}

		// 尝试相对于当前源文档所在目录解析相对路径（如 ../arch/design.md）。
		srcDir := path.Dir(sourceRel)
		if srcDir != "." && srcDir != "" {
			joined := path.Clean(srcDir + "/" + t)
			if hit, ok := exactPath[strings.ToLower(joined)]; ok {
				return hit
			}
			if hit, ok := noExtPath[strings.ToLower(stripDocExt(joined))]; ok {
				return hit
			}
		}

		// 兜底按文件名 stem 匹配（兼容 Obsidian 最短路径 WikiLink）；同名冲突时优先同顶层分组，其次选最短路径。
		stem := strings.ToLower(stripDocExt(path.Base(t)))
		if candidates := byStem[stem]; len(candidates) > 0 {
			if len(candidates) == 1 {
				return candidates[0]
			}
			// Prefer candidate in the same top-level folder, else shortest path
			srcGroup := topGroup(sourceRel)
			best := candidates[0]
			for _, cand := range candidates {
				if topGroup(cand) == srcGroup && topGroup(best) != srcGroup {
					best = cand
					continue
				}
				if topGroup(cand) == topGroup(best) && len(cand) < len(best) {
					best = cand
				}
			}
			return best
		}
		return ""
	}

	inCount := make(map[string]int, len(docs))
	outCount := make(map[string]int, len(docs))
	seenEdge := make(map[string]bool)
	edges := make([]domain.KnowledgeGraphEdge, 0)

	for _, item := range docs {
		src := item.Doc.RelPath
		// 独立 HTML 文档仅作为目标节点接受入链，不扫描其内部文本/脚本作为出边，避免误报。
		if IsHTMLPath(src) {
			continue
		}
		cleaned := stripCodeBlocks(item.Body)
		rawTargets := extractLinks(cleaned)
		for _, rawT := range rawTargets {
			dst := resolveTarget(src, rawT)
			if dst == "" || dst == src {
				continue
			}
			edgeKey := src + "\x00" + dst
			if seenEdge[edgeKey] {
				continue
			}
			seenEdge[edgeKey] = true
			edges = append(edges, domain.KnowledgeGraphEdge{Source: src, Target: dst})
			outCount[src]++
			inCount[dst]++
		}
	}

	groupSet := map[string]bool{}
	nodes := make([]domain.KnowledgeGraphNode, 0, len(docs))
	for _, item := range docs {
		rel := item.Doc.RelPath
		grp := topGroup(rel)
		groupSet[grp] = true
		inL := inCount[rel]
		outL := outCount[rel]
		nodes = append(nodes, domain.KnowledgeGraphNode{
			ID:       rel,
			Title:    item.Doc.Title,
			Group:    grp,
			Degree:   inL + outL,
			InLinks:  inL,
			OutLinks: outL,
		})
	}

	groups := make([]string, 0, len(groupSet))
	for g := range groupSet {
		groups = append(groups, g)
	}
	sort.Strings(groups)

	return domain.KnowledgeGraph{
		KBID:   kb.ID,
		KBName: kb.Name,
		Nodes:  nodes,
		Edges:  edges,
		Groups: groups,
	}
}

func extractLinks(body string) []string {
	var out []string
	for _, m := range wikiLinkRe.FindAllStringSubmatch(body, -1) {
		if len(m) >= 2 {
			out = append(out, m[1])
		}
	}
	for _, m := range mdLinkRe.FindAllStringSubmatch(body, -1) {
		if len(m) < 2 {
			continue
		}
		target := strings.TrimSpace(m[1])
		// Strip optional markdown link title: (foo.md "title")
		if sp := strings.IndexAny(target, " \t"); sp > 0 {
			target = target[:sp]
		}
		low := strings.ToLower(target)
		if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") ||
			strings.HasPrefix(low, "mailto:") || strings.HasPrefix(low, "#") {
			continue
		}
		out = append(out, target)
	}
	return out
}

// stripCodeBlocks 剔除围栏代码块与行内代码段，防止代码样例中的 [[...]] 或 [a](b) 被误识别为文档引用边。
func stripCodeBlocks(s string) string {
	lines := strings.Split(s, "\n")
	inFence := false
	var b strings.Builder
	for _, line := range lines {
		if fenceRe.MatchString(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		b.WriteString(inlineCode.ReplaceAllString(line, ""))
		b.WriteByte('\n')
	}
	return b.String()
}

func stripDocExt(p string) string {
	low := strings.ToLower(p)
	for _, ext := range []string{".markdown", ".md", ".txt", ".html", ".htm"} {
		if strings.HasSuffix(low, ext) {
			return p[:len(p)-len(ext)]
		}
	}
	return p
}

func topGroup(relPath string) string {
	if idx := strings.Index(relPath, "/"); idx > 0 {
		return relPath[:idx]
	}
	return "根目录"
}
