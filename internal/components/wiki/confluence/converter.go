// 文件职责：实现 Confluence Storage Format（XHTML + ac:/ri:/at: 自定义命名空间）与标准 Markdown
// 之间的双向转换器，并同步检测页面中的不可逆复杂宏与布局结构。
//
// 转换约定与边界：
//   - Storage -> Markdown：包裹合成命名空间根节点后以非严格 XML 模式（HTMLAutoClose + HTMLEntity）流式解析，
//     将 ac:structured-macro(code/noformat) 还原为围栏代码块；其余自定义宏与 ac:layout / ac:task-list
//     记入 ComplexMacros 集合并以引用占位提示渲染，供 UpdatePage 写入门禁识别；遇到严重畸形 XML 时回退去标签纯文本；
//   - Markdown -> Storage：支持 ATX 标题、段落、无序/有序列表、引用块、GFM 表格、围栏代码块
//     （转为 ac:structured-macro code + CDATA，自动拆分嵌套 "]]>" 序列）、图片（ac:image + ri:url）、
//     链接与行内样式；行内转换先用控制字符哨兵保护行内代码与 <br /> 再做 XML 转义，防止代码内容被误解析。
package confluence

import (
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// StorageToMarkdown 将 Confluence Storage Format（XHTML）转换为可读 Markdown，
// 同时返回页面是否包含不可逆复杂宏/布局及其去重排序后的名称列表，供写回保护门禁使用。
func StorageToMarkdown(rawStorage string) (string, bool, []string) {
	trimmed := strings.TrimSpace(rawStorage)
	if trimmed == "" {
		return "", false, nil
	}

	wrapped := `<root xmlns:ac="urn:confluence:ac" xmlns:ri="urn:confluence:ri" xmlns:at="urn:confluence:at">` + trimmed + `</root>`
	dec := xml.NewDecoder(strings.NewReader(wrapped))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	dec.Entity = xml.HTMLEntity

	c := &storageParser{
		macrosSeen: map[string]struct{}{},
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			// 容错回退：当上游 Storage Format XML 严重损坏无法解析时，退化为去标签纯文本避免整页读取失败。
			fallback := stripTagsFallback(trimmed)
			return fallback, len(c.macrosSeen) > 0, c.sortedMacros()
		}
		switch t := tok.(type) {
		case xml.StartElement:
			c.handleStart(t)
		case xml.EndElement:
			c.handleEnd(t)
		case xml.CharData:
			c.handleText(string(t))
		}
	}

	md := normalizeMarkdownBlankLines(c.out.String())
	macros := c.sortedMacros()
	return md, len(macros) > 0, macros
}

type listCtx struct {
	ordered bool
	index   int
}

type macroCtx struct {
	name          string
	language      string
	curParam      string
	inPlainBody   bool
	plainBody     strings.Builder
	isCodeLike    bool
	captureInline bool
}

type tableCtx struct {
	rows    [][]string
	curRow  []string
	curCell strings.Builder
	inCell  bool
	isHead  bool
}

type storageParser struct {
	out           strings.Builder
	macrosSeen    map[string]struct{}
	macroStack    []*macroCtx
	listStack     []listCtx
	tableStack    []*tableCtx
	inPre         bool
	inCode        bool
	inBlockquote  int
	linkHrefStack []string
	linkTextStack []*strings.Builder
}

func fullElemName(n xml.Name) string {
	local := strings.ToLower(strings.TrimSpace(n.Local))
	space := strings.ToLower(strings.TrimSpace(n.Space))
	if strings.HasSuffix(space, ":ac") || space == "ac" {
		return "ac:" + local
	}
	if strings.HasSuffix(space, ":ri") || space == "ri" {
		return "ri:" + local
	}
	if strings.HasSuffix(space, ":at") || space == "at" {
		return "at:" + local
	}
	return local
}

func getAttr(attrs []xml.Attr, localName string) string {
	target := strings.ToLower(localName)
	for _, a := range attrs {
		if strings.ToLower(a.Name.Local) == target {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

func (p *storageParser) write(s string) {
	if len(p.linkTextStack) > 0 {
		p.linkTextStack[len(p.linkTextStack)-1].WriteString(s)
		return
	}
	if len(p.tableStack) > 0 && p.tableStack[len(p.tableStack)-1].inCell {
		p.tableStack[len(p.tableStack)-1].curCell.WriteString(s)
		return
	}
	p.out.WriteString(s)
}

func (p *storageParser) recordMacro(name string) {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		n = "unknown"
	}
	p.macrosSeen[n] = struct{}{}
}

func (p *storageParser) sortedMacros() []string {
	if len(p.macrosSeen) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.macrosSeen))
	for k := range p.macrosSeen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (p *storageParser) activeMacro() *macroCtx {
	if len(p.macroStack) == 0 {
		return nil
	}
	return p.macroStack[len(p.macroStack)-1]
}

func (p *storageParser) handleStart(el xml.StartElement) {
	name := fullElemName(el.Name)

	// 位于宏内部时优先捕获参数名（如 code 宏的 language）与纯文本/富文本体标记。
	if m := p.activeMacro(); m != nil {
		switch name {
		case "ac:parameter":
			m.curParam = strings.ToLower(getAttr(el.Attr, "name"))
			return
		case "ac:plain-text-body":
			m.inPlainBody = true
			return
		case "ac:rich-text-body":
			return
		}
	}

	switch name {
	case "root":
		return
	case "ac:structured-macro":
		mName := strings.ToLower(getAttr(el.Attr, "name"))
		codeLike := mName == "code" || mName == "noformat"
		if !codeLike {
			p.recordMacro(mName)
		}
		p.macroStack = append(p.macroStack, &macroCtx{
			name:       mName,
			isCodeLike: codeLike,
		})
	case "ac:layout", "ac:task-list":
		p.recordMacro(name)
	case "ri:attachment":
		fn := getAttr(el.Attr, "filename")
		if fn != "" {
			p.write(fmt.Sprintf("[Attachment: %s]", fn))
		}
	case "ri:page":
		title := getAttr(el.Attr, "content-title")
		if title != "" {
			p.write(fmt.Sprintf("[%s]", title))
		}
	case "ri:url":
		val := getAttr(el.Attr, "value")
		if val != "" {
			p.write(fmt.Sprintf("![](%s)", val))
		}
	case "h1", "h2", "h3", "h4", "h5", "h6":
		lvl, _ := strconv.Atoi(name[1:])
		p.write("\n\n" + strings.Repeat("#", lvl) + " ")
	case "p":
		if len(p.listStack) == 0 && (len(p.tableStack) == 0 || !p.tableStack[len(p.tableStack)-1].inCell) {
			p.write("\n\n")
			if p.inBlockquote > 0 {
				p.write(strings.Repeat("> ", p.inBlockquote))
			}
		}
	case "br":
		if len(p.tableStack) > 0 && p.tableStack[len(p.tableStack)-1].inCell {
			p.write(" ")
		} else {
			p.write("\n")
		}
	case "hr":
		p.write("\n\n---\n\n")
	case "strong", "b":
		p.write("**")
	case "em", "i":
		p.write("*")
	case "del", "s":
		p.write("~~")
	case "code":
		if !p.inPre {
			p.inCode = true
			p.write("`")
		}
	case "pre":
		p.inPre = true
		p.write("\n\n```\n")
	case "blockquote":
		p.inBlockquote++
		p.write("\n\n")
	case "ul":
		p.listStack = append(p.listStack, listCtx{ordered: false})
		if len(p.listStack) == 1 {
			p.write("\n")
		}
	case "ol":
		p.listStack = append(p.listStack, listCtx{ordered: true})
		if len(p.listStack) == 1 {
			p.write("\n")
		}
	case "li":
		indent := ""
		if len(p.listStack) > 1 {
			indent = strings.Repeat("  ", len(p.listStack)-1)
		}
		if len(p.listStack) > 0 {
			top := &p.listStack[len(p.listStack)-1]
			top.index++
			if top.ordered {
				p.write(fmt.Sprintf("\n%s%d. ", indent, top.index))
			} else {
				p.write(fmt.Sprintf("\n%s- ", indent))
			}
		} else {
			p.write("\n- ")
		}
	case "a":
		href := getAttr(el.Attr, "href")
		p.linkHrefStack = append(p.linkHrefStack, href)
		p.linkTextStack = append(p.linkTextStack, &strings.Builder{})
	case "table":
		p.tableStack = append(p.tableStack, &tableCtx{})
	case "tr":
		if len(p.tableStack) > 0 {
			p.tableStack[len(p.tableStack)-1].curRow = nil
		}
	case "th", "td":
		if len(p.tableStack) > 0 {
			tb := p.tableStack[len(p.tableStack)-1]
			tb.curCell.Reset()
			tb.inCell = true
			if name == "th" {
				tb.isHead = true
			}
		}
	}
}

func (p *storageParser) handleEnd(el xml.EndElement) {
	name := fullElemName(el.Name)

	if m := p.activeMacro(); m != nil {
		switch name {
		case "ac:parameter":
			m.curParam = ""
			return
		case "ac:plain-text-body":
			m.inPlainBody = false
			return
		case "ac:rich-text-body":
			return
		case "ac:structured-macro":
			p.macroStack = p.macroStack[:len(p.macroStack)-1]
			if m.isCodeLike {
				lang := strings.TrimSpace(m.language)
				body := strings.TrimRight(m.plainBody.String(), "\n")
				p.write(fmt.Sprintf("\n\n```%s\n%s\n```\n\n", lang, body))
			} else if body := strings.TrimSpace(m.plainBody.String()); body != "" {
				p.write(fmt.Sprintf("\n\n> [Confluence Macro: %s]\n>\n> %s\n\n", m.name, strings.ReplaceAll(body, "\n", "\n> ")))
			} else {
				p.write(fmt.Sprintf("\n\n> [Confluence Macro: %s]\n\n", m.name))
			}
			return
		}
	}

	switch name {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		p.write("\n\n")
	case "strong", "b":
		p.write("**")
	case "em", "i":
		p.write("*")
	case "del", "s":
		p.write("~~")
	case "code":
		if p.inCode {
			p.inCode = false
			p.write("`")
		}
	case "pre":
		p.inPre = false
		p.write("\n```\n\n")
	case "blockquote":
		if p.inBlockquote > 0 {
			p.inBlockquote--
		}
		p.write("\n")
	case "ul", "ol":
		if len(p.listStack) > 0 {
			p.listStack = p.listStack[:len(p.listStack)-1]
		}
		if len(p.listStack) == 0 {
			p.write("\n\n")
		}
	case "a":
		if len(p.linkHrefStack) > 0 && len(p.linkTextStack) > 0 {
			href := p.linkHrefStack[len(p.linkHrefStack)-1]
			text := strings.TrimSpace(p.linkTextStack[len(p.linkTextStack)-1].String())
			p.linkHrefStack = p.linkHrefStack[:len(p.linkHrefStack)-1]
			p.linkTextStack = p.linkTextStack[:len(p.linkTextStack)-1]
			if text == "" {
				text = href
			}
			if href != "" {
				p.write(fmt.Sprintf("[%s](%s)", text, href))
			} else {
				p.write(text)
			}
		}
	case "th", "td":
		if len(p.tableStack) > 0 {
			tb := p.tableStack[len(p.tableStack)-1]
			cell := strings.TrimSpace(strings.ReplaceAll(tb.curCell.String(), "\n", " "))
			cell = strings.ReplaceAll(cell, "|", `\|`)
			tb.curRow = append(tb.curRow, cell)
			tb.inCell = false
			tb.curCell.Reset()
		}
	case "tr":
		if len(p.tableStack) > 0 {
			tb := p.tableStack[len(p.tableStack)-1]
			if len(tb.curRow) > 0 {
				tb.rows = append(tb.rows, tb.curRow)
				tb.curRow = nil
			}
		}
	case "table":
		if len(p.tableStack) > 0 {
			tb := p.tableStack[len(p.tableStack)-1]
			p.tableStack = p.tableStack[:len(p.tableStack)-1]
			p.write("\n\n" + renderMarkdownTable(tb.rows) + "\n\n")
		}
	}
}

func (p *storageParser) handleText(raw string) {
	if m := p.activeMacro(); m != nil {
		if m.curParam != "" {
			if m.curParam == "language" || m.curParam == "lang" {
				m.language = strings.TrimSpace(raw)
			}
			return
		}
		if m.inPlainBody {
			m.plainBody.WriteString(raw)
			return
		}
	}
	if p.inPre || p.inCode {
		p.write(raw)
		return
	}
	// 归一化不间断空格（NBSP），并折叠标签间纯空白节点，避免 Markdown 中产生多余空行。
	text := strings.ReplaceAll(raw, "\u00a0", " ")
	if strings.TrimSpace(text) == "" {
		if strings.Contains(text, " ") {
			p.write(" ")
		}
		return
	}
	p.write(text)
}

func renderMarkdownTable(rows [][]string) string {
	if len(rows) == 0 {
		return ""
	}
	cols := 0
	for _, r := range rows {
		if len(r) > cols {
			cols = len(r)
		}
	}
	if cols == 0 {
		return ""
	}
	var b strings.Builder
	writeRow := func(r []string) {
		b.WriteString("|")
		for i := 0; i < cols; i++ {
			val := ""
			if i < len(r) {
				val = r[i]
			}
			b.WriteString(" " + val + " |")
		}
		b.WriteString("\n")
	}
	writeRow(rows[0])
	b.WriteString("|")
	for i := 0; i < cols; i++ {
		b.WriteString(" --- |")
	}
	b.WriteString("\n")
	for _, r := range rows[1:] {
		writeRow(r)
	}
	return strings.TrimRight(b.String(), "\n")
}

var (
	reMultiBlank = regexp.MustCompile(`\n{3,}`)
	reTagStrip   = regexp.MustCompile(`<[^>]+>`)
)

func normalizeMarkdownBlankLines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = reMultiBlank.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func stripTagsFallback(s string) string {
	txt := reTagStrip.ReplaceAllString(s, " ")
	txt = html.UnescapeString(txt)
	return strings.TrimSpace(txt)
}

// MarkdownToStorage 将标准 Markdown 转换为合法的 Confluence Storage Format XHTML
// （覆盖标题、段落、列表、引用、表格、转写为 ac:structured-macro code 的围栏代码块、图片与行内格式）。
func MarkdownToStorage(md string) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var out strings.Builder
	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			i++
			continue
		}

		// Fenced code block
		if strings.HasPrefix(trimmed, "```") {
			lang := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
			var codeLines []string
			i++
			for i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
				codeLines = append(codeLines, lines[i])
				i++
			}
			if i < len(lines) {
				i++ // consume closing ```
			}
			code := strings.Join(codeLines, "\n")
			code = strings.ReplaceAll(code, "]]>", "]]]]><![CDATA[>")
			out.WriteString(`<ac:structured-macro ac:name="code">`)
			if lang != "" {
				out.WriteString(`<ac:parameter ac:name="language">` + xmlEscapeText(lang) + `</ac:parameter>`)
			}
			out.WriteString(`<ac:plain-text-body><![CDATA[` + code + `]]></ac:plain-text-body></ac:structured-macro>`)
			continue
		}

		// Horizontal rule
		if trimmed == "---" || trimmed == "***" || trimmed == "___" {
			out.WriteString("<hr />")
			i++
			continue
		}

		// ATX Heading
		if level, headingText, ok := parseATXHeading(trimmed); ok {
			out.WriteString(fmt.Sprintf("<h%d>%s</h%d>", level, renderInlineStorage(headingText), level))
			i++
			continue
		}

		// Markdown table (header row + separator row)
		if strings.HasPrefix(trimmed, "|") && i+1 < len(lines) && isMarkdownTableSeparator(lines[i+1]) {
			headerCells := splitMarkdownTableRow(trimmed)
			i += 2
			var bodyRows [][]string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "|") {
				bodyRows = append(bodyRows, splitMarkdownTableRow(strings.TrimSpace(lines[i])))
				i++
			}
			out.WriteString("<table><thead><tr>")
			for _, h := range headerCells {
				out.WriteString("<th>" + renderInlineStorage(h) + "</th>")
			}
			out.WriteString("</tr></thead><tbody>")
			for _, row := range bodyRows {
				out.WriteString("<tr>")
				for cIdx := 0; cIdx < len(headerCells); cIdx++ {
					val := ""
					if cIdx < len(row) {
						val = row[cIdx]
					}
					out.WriteString("<td>" + renderInlineStorage(val) + "</td>")
				}
				out.WriteString("</tr>")
			}
			out.WriteString("</tbody></table>")
			continue
		}

		// Blockquote
		if strings.HasPrefix(trimmed, ">") {
			var qLines []string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">") {
				ql := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), ">"))
				qLines = append(qLines, ql)
				i++
			}
			out.WriteString("<blockquote><p>" + renderInlineStorage(strings.Join(qLines, " ")) + "</p></blockquote>")
			continue
		}

		// Unordered list
		if isUnorderedListItem(trimmed) {
			out.WriteString("<ul>")
			for i < len(lines) && isUnorderedListItem(strings.TrimSpace(lines[i])) {
				item := strings.TrimSpace(strings.TrimSpace(lines[i])[2:])
				out.WriteString("<li>" + renderInlineStorage(item) + "</li>")
				i++
			}
			out.WriteString("</ul>")
			continue
		}

		// Ordered list
		if _, ok := trimOrderedListItem(trimmed); ok {
			out.WriteString("<ol>")
			for i < len(lines) {
				item, ok := trimOrderedListItem(strings.TrimSpace(lines[i]))
				if !ok {
					break
				}
				out.WriteString("<li>" + renderInlineStorage(item) + "</li>")
				i++
			}
			out.WriteString("</ol>")
			continue
		}

		// Paragraph (collect consecutive plain lines)
		var pLines []string
		for i < len(lines) {
			cur := strings.TrimSpace(lines[i])
			if cur == "" || strings.HasPrefix(cur, "```") || strings.HasPrefix(cur, ">") ||
				cur == "---" || cur == "***" || cur == "___" ||
				isUnorderedListItem(cur) {
				break
			}
			if _, _, ok := parseATXHeading(cur); ok {
				break
			}
			if _, ok := trimOrderedListItem(cur); ok {
				break
			}
			if strings.HasPrefix(cur, "|") && i+1 < len(lines) && isMarkdownTableSeparator(lines[i+1]) {
				break
			}
			pLines = append(pLines, cur)
			i++
		}
		if len(pLines) > 0 {
			out.WriteString("<p>" + renderInlineStorage(strings.Join(pLines, "<br />")) + "</p>")
		}
	}
	return out.String()
}

func parseATXHeading(line string) (int, string, bool) {
	level := 0
	for level < len(line) && level < 6 && line[level] == '#' {
		level++
	}
	if level == 0 || level >= len(line) || line[level] != ' ' {
		return 0, "", false
	}
	return level, strings.TrimSpace(line[level+1:]), true
}

func isUnorderedListItem(line string) bool {
	return len(line) >= 2 && (line[0] == '-' || line[0] == '*' || line[0] == '+') && line[1] == ' '
}

var reOrderedItem = regexp.MustCompile(`^\d+\.\s+(.+)$`)

func trimOrderedListItem(line string) (string, bool) {
	m := reOrderedItem.FindStringSubmatch(line)
	if len(m) != 2 {
		return "", false
	}
	return strings.TrimSpace(m[1]), true
}

var reTableSep = regexp.MustCompile(`^\|?(\s*:?-{3,}:?\s*\|)+\s*:?-{3,}:?\s*\|?$`)

func isMarkdownTableSeparator(line string) bool {
	t := strings.TrimSpace(line)
	return strings.Contains(t, "-") && reTableSep.MatchString(t)
}

func splitMarkdownTableRow(line string) []string {
	t := strings.TrimSpace(line)
	t = strings.TrimPrefix(t, "|")
	t = strings.TrimSuffix(t, "|")
	parts := strings.Split(t, "|")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

var (
	reInlineCode = regexp.MustCompile("`([^`]+)`")
	reImage      = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]+)\)`)
	reLink       = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)
	reBold       = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	reItalic     = regexp.MustCompile(`\*([^*]+)\*`)
	reStrike     = regexp.MustCompile(`~~([^~]+)~~`)
)

// renderInlineStorage 将单行/段落内的 Markdown 行内语法转为安全 XHTML：
// 先用 \x00 哨兵保护行内代码与 <br />，对其余文本执行 XML 实体转义后再展开图片/链接/强调标签，
// 最后回填行内代码，确保代码片段中的特殊符号与 Markdown 标记不被二次转义或误替换。
func renderInlineStorage(raw string) string {
	// Protect inline code spans first with unique tokens
	var codeTokens []string
	protected := reInlineCode.ReplaceAllStringFunc(raw, func(m string) string {
		inner := m[1 : len(m)-1]
		idx := len(codeTokens)
		codeTokens = append(codeTokens, "<code>"+xmlEscapeText(inner)+"</code>")
		return fmt.Sprintf("\x00CODE%d\x00", idx)
	})

	// Protect <br /> inserted for multi-line paragraphs
	protected = strings.ReplaceAll(protected, "<br />", "\x00BR\x00")
	escaped := xmlEscapeText(protected)

	// Images & Links
	escaped = reImage.ReplaceAllStringFunc(escaped, func(m string) string {
		sm := reImage.FindStringSubmatch(m)
		return fmt.Sprintf(`<ac:image ac:alt="%s"><ri:url ri:value="%s" /></ac:image>`, sm[1], sm[2])
	})
	escaped = reLink.ReplaceAllStringFunc(escaped, func(m string) string {
		sm := reLink.FindStringSubmatch(m)
		return fmt.Sprintf(`<a href="%s">%s</a>`, sm[2], sm[1])
	})
	escaped = reBold.ReplaceAllString(escaped, "<strong>$1</strong>")
	escaped = reItalic.ReplaceAllString(escaped, "<em>$1</em>")
	escaped = reStrike.ReplaceAllString(escaped, "<del>$1</del>")
	escaped = strings.ReplaceAll(escaped, "\x00BR\x00", "<br />")

	for idx, tok := range codeTokens {
		escaped = strings.ReplaceAll(escaped, fmt.Sprintf("\x00CODE%d\x00", idx), tok)
	}
	return escaped
}

func xmlEscapeText(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
	)
	return r.Replace(s)
}
