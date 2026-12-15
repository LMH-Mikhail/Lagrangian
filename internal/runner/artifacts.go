package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

type stepArtifactEntry struct {
	Seq        int
	StageTitle string
	Status     string
	Path       string
	Chars      int
}

// runArtifacts manages an isolated, writable scratch/artifact directory strictly
// outside any Git repository for a single AutoRun. Every completed step's full
// untruncated output is persisted here so downstream steps (especially final
// synthesis steps or resumed attempts) can read full prior outputs from disk
// without blowing up prompt/session context or mutating read-only repositories.
type runArtifacts struct {
	mu      sync.Mutex
	dir     string
	entries map[int]stepArtifactEntry
}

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

// SaveStepOutput writes the full untruncated output of a step to step-NN.md
// and refreshes INDEX.md in the artifacts directory.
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

// DescribeForPrompt builds a concise prompt block informing the agent about
// the isolated writable scratch directory and any already-persisted prior step files.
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
