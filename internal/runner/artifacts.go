// artifacts.go 管理单次 AutoRun 在 Git 仓库之外的隔离产物暂存目录。
// 每一步执行完成后将完整、未截断的输出落盘到 step-NN.md 并刷新 INDEX.md，
// 使下游步骤（尤其是汇总步骤或断点续跑）可直接读取原始长输出，既避免撑爆 Prompt 上下文，
// 也确保 readonly 只读模式下不会污染任何 Git 仓库工作区。
package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// stepArtifactEntry 记录单个已落盘步骤产物的元信息，用于生成 INDEX.md 与 Prompt 索引。
type stepArtifactEntry struct {
	Seq        int
	StageTitle string
	Status     string
	Path       string
	Chars      int
}

// runArtifacts 管理单次 AutoRun 的隔离可写暂存目录（严格位于 Git 仓库之外）。
// 并发安全地持久化各步骤完整输出并维护目录索引，供跨步骤引用及断点恢复复用。
type runArtifacts struct {
	mu      sync.Mutex
	dir     string
	entries map[int]stepArtifactEntry
}

// newRunArtifacts 初始化当前运行的独立产物目录；若存在历史落盘文件（如暂停恢复或重试），
// 会自动扫描恢复已有索引，避免覆盖或丢失前序产物引用。
func newRunArtifacts(runID, worktreeBaseDir string) *runArtifacts {
	slug := sanitizeBranchPart(runID)
	var base string
	if strings.TrimSpace(worktreeBaseDir) != "" {
		base = filepath.Join(filepath.Dir(strings.TrimRight(worktreeBaseDir, string(filepath.Separator))), "run-artifacts")
	} else {
		base = filepath.Join(os.TempDir(), "lagrangian-run-artifacts")
	}
	dir := filepath.Join(base, slug)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil
	}
	ra := &runArtifacts{
		dir:     dir,
		entries: map[int]stepArtifactEntry{},
	}
	ra.loadExisting()
	return ra
}

func (ra *runArtifacts) Dir() string {
	if ra == nil {
		return ""
	}
	return ra.dir
}

func (ra *runArtifacts) loadExisting() {
	des, err := os.ReadDir(ra.dir)
	if err != nil {
		return
	}
	for _, de := range des {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if !strings.HasPrefix(name, "step-") || !strings.HasSuffix(name, ".md") {
			continue
		}
		var seq int
		if _, err := fmt.Sscanf(name, "step-%d.md", &seq); err != nil || seq <= 0 {
			continue
		}
		full := filepath.Join(ra.dir, name)
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		ra.entries[seq] = stepArtifactEntry{
			Seq:        seq,
			StageTitle: fmt.Sprintf("步骤 %d", seq),
			Status:     "saved",
			Path:       full,
			Chars:      len([]rune(string(data))),
		}
	}
}

// SaveStepOutput 将步骤完整、未截断输出写入 step-NN.md 并同步更新 INDEX.md。
// 空内容或非法步骤序号直接忽略，返回落盘绝对路径（失败时返回空串）。
func (ra *runArtifacts) SaveStepOutput(seq int, stageTitle, status, body string) string {
	if ra == nil || seq <= 0 {
		return ""
	}
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return ""
	}
	ra.mu.Lock()
	defer ra.mu.Unlock()

	filename := fmt.Sprintf("step-%02d.md", seq)
	fullPath := filepath.Join(ra.dir, filename)
	if err := os.WriteFile(fullPath, []byte(trimmed+"\n"), 0o644); err != nil {
		return ""
	}
	ra.entries[seq] = stepArtifactEntry{
		Seq:        seq,
		StageTitle: strings.TrimSpace(stageTitle),
		Status:     strings.TrimSpace(status),
		Path:       fullPath,
		Chars:      len([]rune(trimmed)),
	}
	ra.writeIndexLocked()
	return fullPath
}

func (ra *runArtifacts) writeIndexLocked() {
	seqs := make([]int, 0, len(ra.entries))
	for seq := range ra.entries {
		seqs = append(seqs, seq)
	}
	sort.Ints(seqs)
	var b strings.Builder
	b.WriteString("# Run Step Artifacts Index\n\n")
	for _, seq := range seqs {
		e := ra.entries[seq]
		b.WriteString(fmt.Sprintf("- Step %02d (%s) [%s]: `%s` (%d 字符)\n", e.Seq, e.StageTitle, e.Status, e.Path, e.Chars))
	}
	_ = os.WriteFile(filepath.Join(ra.dir, "INDEX.md"), []byte(b.String()), 0o644)
}

// DescribeForPrompt 生成注入给 Agent 的暂存目录说明与前序步骤产物索引。
// 在 readonly 模式下显式告知 Agent 严禁改仓库、应将长文档分段落盘至该目录，
// 以规避单条长回复触发静默超时并保证只读红线不被突破。
func (ra *runArtifacts) DescribeForPrompt(workspaceMode string) string {
	if ra == nil || ra.dir == "" {
		return ""
	}
	ra.mu.Lock()
	seqs := make([]int, 0, len(ra.entries))
	for seq := range ra.entries {
		seqs = append(seqs, seq)
	}
	sort.Ints(seqs)
	snapshot := make([]stepArtifactEntry, 0, len(seqs))
	for _, seq := range seqs {
		snapshot = append(snapshot, ra.entries[seq])
	}
	ra.mu.Unlock()

	var b strings.Builder
	b.WriteString("\n# 运行产物暂存目录（独立于 Git 仓库之外）\n")
	b.WriteString("- 目录路径: `" + ra.dir + "`\n")
	if strings.EqualFold(strings.TrimSpace(workspaceMode), "readonly") {
		b.WriteString("- 使用规则: 当前为 `readonly` 模式，严禁修改任何 Git 仓库目录内文件；但**允许且推荐**将长文档分析、草稿或中间产物按小节分段写入/追加到上述暂存目录，并在最终回复中给出核心结论与落盘文件路径（避免单条回复过长引发静默超时）。\n")
	} else {
		b.WriteString("- 使用规则: 可将跨步骤共享的分析草稿、长文档报告或中间产物写入上述暂存目录，不会污染 Git 工作区。\n")
	}
	if len(snapshot) > 0 {
		b.WriteString("- 已落盘的前序步骤完整输出（按需直接读取完整文件，勿仅依赖截断摘要）：\n")
		for _, e := range snapshot {
			b.WriteString(fmt.Sprintf("  - 步骤 %02d（%s，%d 字符）: `%s`\n", e.Seq, e.StageTitle, e.Chars, e.Path))
		}
	}
	return b.String()
}
