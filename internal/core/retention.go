// 文件职责：实现平台三层淘汰与清理引擎（内存缓存过期驱逐、SQLite 过程/历史表按配置裁剪、
// 磁盘 Worktree 与 run-artifacts 安全回收），同时提供只读存储占用观测与 Dry-Run 预览能力。
// 关键不变量：
//   - 并发互斥：真实清理通过 retentionMu 防重入，避免定时任务与手动触发并发删除同一目录；
//   - 安全优先：保留天数为 0 的类目严格跳过；删除本地 Worktree 前必须先归档验收截图/产物；
//     活跃运行（queued/claimed/running/waiting_input）对应的目录与记录永不触碰；
//     仅允许删除位于受管 data_dir 下的 worktrees / run-artifacts / staged 子目录。
package core

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

// MemoryEvictionStats 汇总单次进程内内存缓存过期淘汰结果（供日志与单元测试校验）。
type MemoryEvictionStats struct {
	AutoLinkSettledRemoved int
	CronExecutedRemoved    int
	LLMCooldownRemoved     int
	CodeHostUserRemoved    int
}

// Total 返回本次内存淘汰清理的总条目数。
func (m MemoryEvictionStats) Total() int {
	return m.AutoLinkSettledRemoved + m.CronExecutedRemoved + m.LLMCooldownRemoved + m.CodeHostUserRemoved
}

// claimCronSlot 原子检查并占用指定分钟槽去重键，返回 true 表示本次抢占成功应继续执行，
// 返回 false 表示该分钟槽已执行过，需跳过防重复触发。
func (s *Service) claimCronSlot(dedupeKey string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cronExecuted == nil {
		s.cronExecuted = map[string]time.Time{}
	}
	if _, exists := s.cronExecuted[dedupeKey]; exists {
		return false
	}
	s.cronExecuted[dedupeKey] = now
	return true
}

// EvictExpiredMemoryCaches 回收全部进程内短寿命缓存与去重映射中的过期条目，
// 防止常驻服务端内存随时间无界增长。
func (s *Service) EvictExpiredMemoryCaches(now time.Time) MemoryEvictionStats {
	if now.IsZero() {
		now = time.Now()
	}
	var stats MemoryEvictionStats

	// 1. autoLinkSettledAt：过期 TTL + 5000 条硬上限驱逐
	s.autoLinkCacheMu.Lock()
	if len(s.autoLinkSettledAt) > 0 {
		stats.AutoLinkSettledRemoved = s.evictAutoLinkSettledLocked(now)
	}
	if len(s.codeHostUserCache) > 0 {
		for k, entry := range s.codeHostUserCache {
			if now.Sub(entry.loadedAt) >= codeHostUserCacheTTL {
				delete(s.codeHostUserCache, k)
				stats.CodeHostUserRemoved++
			}
		}
	}
	s.autoLinkCacheMu.Unlock()

	// 2. cronExecuted：清理超过 2 小时的历史分钟槽去重键
	s.mu.Lock()
	for k, ts := range s.cronExecuted {
		if now.Sub(ts) >= cronExecutedRetentionTTL {
			delete(s.cronExecuted, k)
			stats.CronExecutedRemoved++
		}
	}
	s.mu.Unlock()

	// 3. llmCooldownUntil：清理已过冷却期的模型节点记录
	s.llmCooldownMu.Lock()
	for k, until := range s.llmCooldownUntil {
		if !now.Before(until) {
			delete(s.llmCooldownUntil, k)
			stats.LLMCooldownRemoved++
		}
	}
	s.llmCooldownMu.Unlock()

	return stats
}

// GetStorageStats 统计 SQLite 主库与 WAL 文件体积、核心表行数、各受管磁盘目录占用及最近一次清理报告。
func (s *Service) GetStorageStats(ctx context.Context) (domain.StorageStats, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.StorageStats{}, err
	}
	tables, err := store.GetStorageTableStats(ctx)
	if err != nil {
		return domain.StorageStats{}, err
	}

	dbBytes := fileSizeIfExists(cfg.Storage.DBPath)
	walBytes := fileSizeIfExists(cfg.Storage.DBPath + "-wal")
	dataDir := cfg.Storage.DataDir

	dirSpecs := []struct {
		key   string
		label string
		path  string
	}{
		{key: "worktrees", label: "自动执行隔离 Worktree", path: filepath.Join(dataDir, "worktrees")},
		{key: "run_artifacts", label: "自动执行产出与截图归档", path: filepath.Join(dataDir, "run-artifacts")},
		{key: "attachments", label: "任务与进展附件（红线资产）", path: cfg.Storage.AttachmentsDir},
		{key: "kb_mirrors", label: "远端知识库 Git 镜像", path: filepath.Join(dataDir, "kb-mirrors")},
		{key: "repo_mirrors", label: "远端代码仓 Git 镜像", path: filepath.Join(dataDir, "repo-mirrors")},
	}

	dirs := make([]domain.StorageDirectoryStat, 0, len(dirSpecs))
	totalDisk := dbBytes + walBytes
	for _, ds := range dirSpecs {
		st := measureDirectoryStat(ds.key, ds.label, ds.path)
		dirs = append(dirs, st)
		totalDisk += st.Bytes
	}

	s.lastRetentionMu.RLock()
	var lastCopy *domain.RetentionCleanupReport
	if s.lastRetention != nil {
		cp := *s.lastRetention
		cp.Items = append([]domain.RetentionCleanupItem(nil), s.lastRetention.Items...)
		cp.Warnings = append([]string(nil), s.lastRetention.Warnings...)
		lastCopy = &cp
	}
	s.lastRetentionMu.RUnlock()

	return domain.StorageStats{
		DBPath:         cfg.Storage.DBPath,
		DBBytes:        dbBytes,
		WALBytes:       walBytes,
		TotalDiskBytes: totalDisk,
		Tables:         tables,
		Directories:    dirs,
		LastCleanup:    lastCopy,
		MeasuredAt:     time.Now().UTC(),
	}, nil
}

// PreviewRetentionCleanup 以只读 Dry-Run 模式评估当前保留配置下预计可清理的条目数与释放空间。
func (s *Service) PreviewRetentionCleanup(ctx context.Context) (domain.RetentionCleanupReport, error) {
	return s.executeRetentionCleanup(ctx, "preview", true)
}

// RunRetentionCleanup 按当前 RetentionConfig 执行一次完整的内存 + 数据库 + 磁盘清理，
// 并将本次清理报告保存在内存中供管理界面展示。
func (s *Service) RunRetentionCleanup(ctx context.Context, trigger string) (domain.RetentionCleanupReport, error) {
	if strings.TrimSpace(trigger) == "" {
		trigger = "manual"
	}
	s.retentionMu.Lock()
	if s.retentionRunning {
		s.retentionMu.Unlock()
		return domain.RetentionCleanupReport{}, fmt.Errorf("%w: 数据清理任务正在执行中，请稍候", ErrValidation)
	}
	s.retentionRunning = true
	s.retentionMu.Unlock()
	defer func() {
		s.retentionMu.Lock()
		s.retentionRunning = false
		s.retentionMu.Unlock()
	}()

	report, err := s.executeRetentionCleanup(ctx, trigger, false)
	if err != nil {
		return domain.RetentionCleanupReport{}, err
	}
	s.lastRetentionMu.Lock()
	cp := report
	cp.Items = append([]domain.RetentionCleanupItem(nil), report.Items...)
	cp.Warnings = append([]string(nil), report.Warnings...)
	s.lastRetention = &cp
	s.lastRetentionMu.Unlock()

	if report.TotalRemoved > 0 || report.TotalFreedByte > 0 {
		log.Printf("[retention] trigger=%s removed=%d freed_bytes=%d duration=%dms",
			report.Trigger, report.TotalRemoved, report.TotalFreedByte, report.DurationMS)
	}
	return report, nil
}

func (s *Service) executeRetentionCleanup(ctx context.Context, trigger string, dryRun bool) (domain.RetentionCleanupReport, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.RetentionCleanupReport{}, err
	}
	now := time.Now().UTC()
	rc := cfg.Retention
	report := domain.RetentionCleanupReport{
		Trigger:   trigger,
		DryRun:    dryRun,
		StartedAt: now,
		Items:     make([]domain.RetentionCleanupItem, 0, 13),
	}

	addItem := func(it domain.RetentionCleanupItem) {
		report.Items = append(report.Items, it)
		report.TotalRemoved += it.Count
		report.TotalFreedByte += it.FreedBytes
	}

	// 1. 内存缓存过期统计/淘汰（始终启用）
	memCount := int64(0)
	if dryRun {
		memCount = s.countExpiredMemoryEntries(now)
	} else {
		memCount = int64(s.EvictExpiredMemoryCaches(now).Total())
	}
	addItem(domain.RetentionCleanupItem{
		Key:      "memory_caches",
		Label:    "进程内过期缓存（自动关联冷却 / Cron 去重 / 模型冷却）",
		Category: "memory",
		Enabled:  true,
		Count:    memCount,
	})

	dbDeletedTotal := int64(0)

	// 2. 数据库过程表（默认开启）
	runDBPrune := func(key, label string, days int, fn func(context.Context, time.Time, bool) (int64, error)) {
		it := domain.RetentionCleanupItem{
			Key:           key,
			Label:         label,
			Category:      "database",
			RetentionDays: days,
			Enabled:       days > 0,
		}
		if days <= 0 {
			it.Note = "已设为永久保留（0 天）"
			addItem(it)
			return
		}
		cutoff := now.AddDate(0, 0, -days)
		n, perr := fn(ctx, cutoff, dryRun)
		if perr != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s 失败: %v", label, perr))
		} else {
			it.Count = n
			if !dryRun {
				dbDeletedTotal += n
			}
		}
		addItem(it)
	}

	runDBPrune("outbox_messages", "机器人已发送/死信发件箱", rc.OutboxMessagesDays, store.PruneOutboxMessages)
	runDBPrune("bot_pending_actions", "机器人已过期/已处理确认记录", rc.BotPendingActionsDays, store.PruneBotPendingActions)
	runDBPrune("branch_action_jobs", "Git 分支历史操作与过期预览", rc.BranchActionJobsDays, store.PruneBranchActionJobs)
	runDBPrune("auto_run_events", "已终态自动执行实时事件与插话", rc.AutoRunEventsDays, store.PruneAutoRunEventsAndSteers)

	// 3. 磁盘 Worktree 回收（已通过/已取消默认 7 天；失败/待复核默认 0 永久保留）
	runWorktreeCleanup := func(key, label string, days int, statuses []string) {
		it := domain.RetentionCleanupItem{
			Key:           key,
			Label:         label,
			Category:      "disk",
			RetentionDays: days,
			Enabled:       days > 0,
		}
		if days <= 0 {
			it.Note = "已设为永久保留（0 天）"
			addItem(it)
			return
		}
		cutoff := now.AddDate(0, 0, -days)
		runs, lerr := store.ListStaleWorktreeAutoRuns(ctx, statuses, cutoff)
		if lerr != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s 查询失败: %v", label, lerr))
			addItem(it)
			return
		}
		for _, r := range runs {
			sz := measureWorktreeBytes(r)
			if dryRun {
				it.Count++
				it.FreedBytes += sz
				continue
			}
			if _, cerr := s.CleanupRunWorktree(ctx, r.ID); cerr != nil {
				report.Warnings = append(report.Warnings, fmt.Sprintf("清理 Worktree (%s) 失败: %v", r.ID, cerr))
				continue
			}
			it.Count++
			it.FreedBytes += sz
		}
		addItem(it)
	}
	runWorktreeCleanup("succeeded_worktrees", "已通过/已取消的隔离 Worktree（删前自动归档截图）", rc.SucceededWorktreeDays, []string{"succeeded", "canceled"})
	runWorktreeCleanup("failed_worktrees", "失败/待复核的隔离 Worktree 现场", rc.FailedWorktreeDays, []string{"failed", "needs_review"})

	// 4. 磁盘 run-artifacts/<runID> 及孤儿 worktrees 目录回收
	artItem := domain.RetentionCleanupItem{
		Key:           "run_artifacts",
		Label:         "已终态运行的产物目录与孤儿临时工作区",
		Category:      "disk",
		RetentionDays: rc.RunArtifactsDays,
		Enabled:       rc.RunArtifactsDays > 0,
	}
	if rc.RunArtifactsDays <= 0 {
		artItem.Note = "已设为永久保留（0 天）"
	} else {
		cnt, freed, warns := s.cleanupRunArtifactsAndOrphans(ctx, store, cfg.Storage.DataDir, now.AddDate(0, 0, -rc.RunArtifactsDays), now.Add(-24*time.Hour), dryRun)
		artItem.Count = cnt
		artItem.FreedBytes = freed
		report.Warnings = append(report.Warnings, warns...)
	}
	addItem(artItem)

	// 5. 数据库中长期历史表（默认 0 永久保留，按需开启）
	autoRunItem := domain.RetentionCleanupItem{
		Key:           "auto_runs",
		Label:         "已终态自动执行主记录与阶段日志",
		Category:      "database",
		RetentionDays: rc.AutoRunsDays,
		Enabled:       rc.AutoRunsDays > 0,
	}
	if rc.AutoRunsDays <= 0 {
		autoRunItem.Note = "已设为永久保留（0 天）"
	} else {
		cutoff := now.AddDate(0, 0, -rc.AutoRunsDays)
		runs, lerr := store.ListExpiredTerminalAutoRuns(ctx, cutoff)
		if lerr != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("查询超期自动执行记录失败: %v", lerr))
		} else {
			for _, r := range runs {
				if dryRun {
					autoRunItem.Count++
					continue
				}
				if !r.WorktreeCleaned && r.WorktreePath != "" {
					if _, cerr := s.CleanupRunWorktree(ctx, r.ID); cerr != nil {
						report.Warnings = append(report.Warnings, fmt.Sprintf("删除运行 %s 前清理 Worktree 失败: %v", r.ID, cerr))
					}
				}
				if derr := store.DeleteAutoRunCascade(ctx, r.ID); derr != nil {
					report.Warnings = append(report.Warnings, fmt.Sprintf("删除自动执行记录 %s 失败: %v", r.ID, derr))
					continue
				}
				autoRunItem.Count++
				dbDeletedTotal++
			}
		}
	}
	addItem(autoRunItem)

	runDBPrune("external_runs", "已终态外部编排同步记录", rc.ExternalRunsDays, store.PruneExternalRuns)
	runDBPrune("report_snapshots", "历史工作报告快照（每模板至少保留最新 1 条）", rc.ReportSnapshotsDays, store.PruneReportSnapshots)
	runDBPrune("unlinked_agent_threads", "未关联任何任务的旧 AI 对话与屏蔽墓碑", rc.UnlinkedAgentThreadsDays, store.PruneUnlinkedAgentThreads)

	// 5.5 宿主机工具链编译缓存与过期临时运行目录（可选，默认 0 关闭；存在运行中自动任务时自动跳过）
	hasRunningAutoRun := s.hasRunningLocalAutoRun(ctx, store)
	addItem(s.cleanupHostToolchainCaches(rc.ToolchainCacheMaxGB, hasRunningAutoRun, dryRun, &report.Warnings))
	addItem(s.cleanupHostTempRuntimeCaches(now, rc.TempRuntimeCacheDays, hasRunningAutoRun, dryRun, &report.Warnings))

	// 6. 实际清理删除数据库行后，执行 WAL 截断检查点回收磁盘文件体积
	if !dryRun && dbDeletedTotal > 0 {
		if cerr := store.CheckpointWAL(ctx); cerr != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("SQLite WAL 空间回收失败: %v", cerr))
		}
	}

	report.FinishedAt = time.Now().UTC()
	report.DurationMS = report.FinishedAt.Sub(report.StartedAt).Milliseconds()
	return report, nil
}

func (s *Service) countExpiredMemoryEntries(now time.Time) int64 {
	var total int64
	s.autoLinkCacheMu.RLock()
	for _, t := range s.autoLinkSettledAt {
		if now.Sub(t) >= autoLinkSettledMaxTTL {
			total++
		}
	}
	if overflow := len(s.autoLinkSettledAt) - autoLinkSettledMaxEntries; overflow > 0 {
		total += int64(overflow)
	}
	for _, entry := range s.codeHostUserCache {
		if now.Sub(entry.loadedAt) >= codeHostUserCacheTTL {
			total++
		}
	}
	s.autoLinkCacheMu.RUnlock()

	s.mu.RLock()
	for _, ts := range s.cronExecuted {
		if now.Sub(ts) >= cronExecutedRetentionTTL {
			total++
		}
	}
	s.mu.RUnlock()

	s.llmCooldownMu.RLock()
	for _, until := range s.llmCooldownUntil {
		if !now.Before(until) {
			total++
		}
	}
	s.llmCooldownMu.RUnlock()
	return total
}

func (s *Service) cleanupRunArtifactsAndOrphans(
	ctx context.Context,
	store *storage.Store,
	dataDir string,
	artifactCutoff time.Time,
	orphanWorktreeCutoff time.Time,
	dryRun bool,
) (int64, int64, []string) {
	var count, freed int64
	var warnings []string

	metas, err := store.ListAutoRunRetentionMeta(ctx)
	if err != nil {
		return 0, 0, []string{fmt.Sprintf("读取运行元数据失败: %v", err)}
	}
	metaBySlug := make(map[string]storage.AutoRunRetentionMeta, len(metas))
	referencedWorktreePaths := make(map[string]bool, len(metas))
	for _, m := range metas {
		metaBySlug[sanitizeRetentionSlug(m.ID)] = m
		metaBySlug[m.ID] = m
		if m.WorktreePath != "" && (!m.WorktreeCleaned || isActiveAutoRunStatus(m.Status)) {
			if abs, aerr := filepath.Abs(m.WorktreePath); aerr == nil {
				referencedWorktreePaths[abs] = true
			}
		}
	}

	// 1. 清理 run-artifacts/<runID>/（跳过所有活跃运行，仅回收终态超期或数据库已不存在的孤儿产物目录）
	artRoot := filepath.Join(dataDir, "run-artifacts")
	if entries, rerr := os.ReadDir(artRoot); rerr == nil {
		for _, de := range entries {
			if !de.IsDir() {
				continue
			}
			dirPath := filepath.Join(artRoot, de.Name())
			m, known := metaBySlug[de.Name()]
			if known {
				if isActiveAutoRunStatus(m.Status) {
					continue
				}
				refTime := m.FinishedAt
				if refTime.IsZero() {
					refTime = m.UpdatedAt
				}
				if refTime.IsZero() || !refTime.Before(artifactCutoff) {
					continue
				}
			} else {
				info, ierr := de.Info()
				if ierr != nil || !info.ModTime().Before(artifactCutoff) {
					continue
				}
			}
			sz, _ := dirBytesAndFiles(dirPath)
			if dryRun {
				count++
				freed += sz
				continue
			}
			if rmErr := os.RemoveAll(dirPath); rmErr != nil {
				warnings = append(warnings, fmt.Sprintf("移除产物目录 %s 失败: %v", de.Name(), rmErr))
				continue
			}
			count++
			freed += sz
		}
	}

	// 2. 清理 worktrees/ 下的孤儿残留目录（无任何未清理/活跃 AutoRun 引用且超过 24 小时未变动）
	wtRoot := filepath.Join(dataDir, "worktrees")
	if entries, rerr := os.ReadDir(wtRoot); rerr == nil {
		for _, de := range entries {
			if !de.IsDir() {
				continue
			}
			dirPath := filepath.Join(wtRoot, de.Name())
			absPath, aerr := filepath.Abs(dirPath)
			if aerr != nil || referencedWorktreePaths[absPath] {
				continue
			}
			info, ierr := de.Info()
			if ierr != nil || !info.ModTime().Before(orphanWorktreeCutoff) {
				continue
			}
			sz, _ := dirBytesAndFiles(dirPath)
			if dryRun {
				count++
				freed += sz
				continue
			}
			if rmErr := os.RemoveAll(dirPath); rmErr != nil {
				warnings = append(warnings, fmt.Sprintf("移除孤儿工作区 %s 失败: %v", de.Name(), rmErr))
				continue
			}
			count++
			freed += sz
		}
	}
	return count, freed, warnings
}

func isActiveAutoRunStatus(status string) bool {
	switch status {
	case "queued", "claimed", "running", "waiting_input":
		return true
	default:
		return false
	}
}

func sanitizeRetentionSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "run"
	}
	return out
}

func fileSizeIfExists(p string) int64 {
	if strings.TrimSpace(p) == "" {
		return 0
	}
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return 0
	}
	return info.Size()
}

func measureWorktreeBytes(r domain.AutoRun) int64 {
	if strings.TrimSpace(r.WorktreePath) == "" {
		return 0
	}
	sz, _ := dirBytesAndFiles(r.WorktreePath)
	return sz
}

func measureDirectoryStat(key, label, root string) domain.StorageDirectoryStat {
	st := domain.StorageDirectoryStat{
		Key:   key,
		Label: label,
		Path:  root,
	}
	if strings.TrimSpace(root) == "" {
		return st
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return st
	}
	st.Exists = true
	if entries, rerr := os.ReadDir(root); rerr == nil {
		st.EntryCount = len(entries)
	}
	st.Bytes, st.FileCount = dirBytesAndFiles(root)
	return st
}

func dirBytesAndFiles(root string) (int64, int) {
	var totalBytes int64
	var files int
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			totalBytes += info.Size()
			files++
		}
		return nil
	})
	return totalBytes, files
}

type hostCacheDirSpec struct {
	name string
	path string
}

var (
	resolveHostToolchainCacheDirs = defaultHostToolchainCacheDirs
	resolveHostTempRuntimeTargets = defaultHostTempRuntimeTargets
	hostToolchainCacheUnitBytes   = int64(1 << 30)
)

func defaultHostToolchainCacheDirs() []hostCacheDirSpec {
	seen := map[string]bool{}
	var out []hostCacheDirSpec
	add := func(name, p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil || seen[abs] {
			return
		}
		if info, serr := os.Stat(abs); serr != nil || !info.IsDir() {
			return
		}
		seen[abs] = true
		out = append(out, hostCacheDirSpec{name: name, path: abs})
	}
	if gocache := strings.TrimSpace(os.Getenv("GOCACHE")); gocache != "" && strings.ToLower(gocache) != "off" {
		add("go-build", gocache)
	}
	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		add("go-build", filepath.Join(cacheDir, "go-build"))
		add("pip", filepath.Join(cacheDir, "pip"))
		add("homebrew-downloads", filepath.Join(cacheDir, "Homebrew", "downloads"))
	}
	return out
}

func defaultHostTempRuntimeTargets() (tempDir string, chromeCloneDir string) {
	td := strings.TrimSpace(os.TempDir())
	if td == "" {
		return "", ""
	}
	td = filepath.Clean(td)
	// macOS per-user temp root is /var/folders/<x>/<y>/T; sibling X/com.google.Chrome.code_sign_clone holds Chrome clones.
	if filepath.Base(td) == "T" {
		cand := filepath.Join(filepath.Dir(td), "X", "com.google.Chrome.code_sign_clone")
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			chromeCloneDir = cand
		}
	}
	return td, chromeCloneDir
}

func (s *Service) hasRunningLocalAutoRun(ctx context.Context, store *storage.Store) bool {
	metas, err := store.ListAutoRunRetentionMeta(ctx)
	if err != nil {
		return true
	}
	for _, m := range metas {
		if m.Status == "running" || m.Status == "claimed" {
			return true
		}
	}
	return false
}

// cleanupHostToolchainCaches 按上限阈值（GB）清理宿主机标准工具链编译缓存（Go/pip/Homebrew 下载缓存）。
// 仅在无活跃运行中任务且总占用超过上限时执行，保留目录本身避免影响后续构建。
func (s *Service) cleanupHostToolchainCaches(maxGB int, hasRunning bool, dryRun bool, warnings *[]string) domain.RetentionCleanupItem {
	it := domain.RetentionCleanupItem{
		Key:           "host_toolchain_caches",
		Label:         "宿主机工具链编译缓存（Go / pip / Homebrew，超上限触发）",
		Category:      "disk",
		RetentionDays: maxGB,
		Enabled:       maxGB > 0,
	}
	if maxGB <= 0 {
		it.Note = "未启用（0 = 不清理）"
		return it
	}
	dirs := resolveHostToolchainCacheDirs()
	var totalBytes int64
	sizes := make([]int64, len(dirs))
	for i, d := range dirs {
		sz, _ := dirBytesAndFiles(d.path)
		sizes[i] = sz
		totalBytes += sz
	}
	threshold := int64(maxGB) * hostToolchainCacheUnitBytes
	if totalBytes < threshold {
		it.Note = fmt.Sprintf("当前 %.2f GB，未超过上限 %d GB", float64(totalBytes)/float64(1<<30), maxGB)
		return it
	}
	if hasRunning {
		it.Note = fmt.Sprintf("当前 %.2f GB，存在运行中自动任务已跳过", float64(totalBytes)/float64(1<<30))
		return it
	}
	for i, d := range dirs {
		if sizes[i] <= 0 {
			continue
		}
		if dryRun {
			it.Count++
			it.FreedBytes += sizes[i]
			continue
		}
		entries, rerr := os.ReadDir(d.path)
		if rerr != nil {
			*warnings = append(*warnings, fmt.Sprintf("读取工具链缓存目录 %s 失败: %v", d.name, rerr))
			continue
		}
		var removedAny bool
		for _, e := range entries {
			if rmErr := os.RemoveAll(filepath.Join(d.path, e.Name())); rmErr != nil {
				*warnings = append(*warnings, fmt.Sprintf("清理工具链缓存 %s/%s 失败: %v", d.name, e.Name(), rmErr))
				continue
			}
			removedAny = true
		}
		if removedAny {
			it.Count++
			it.FreedBytes += sizes[i]
		}
	}
	return it
}

func isManagedHostTempEntry(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{
		"go-build",
		"playwright_chromiumdev_profile-",
		"playwright-artifacts-",
		"puppeteer_dev_chrome_profile-",
		"chrome-css-",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// cleanupHostTempRuntimeCaches 清理系统临时目录中超期的通用编译/无头浏览器临时目录及 Chrome 签名克隆。
// 强制保留最近至少 1 小时内变动的条目，且存在运行中自动任务时跳过以防影响正在执行的浏览器验证。
func (s *Service) cleanupHostTempRuntimeCaches(now time.Time, days int, hasRunning bool, dryRun bool, warnings *[]string) domain.RetentionCleanupItem {
	it := domain.RetentionCleanupItem{
		Key:           "host_temp_runtime_caches",
		Label:         "宿主机过期浏览器与编译临时目录",
		Category:      "disk",
		RetentionDays: days,
		Enabled:       days > 0,
	}
	if days <= 0 {
		it.Note = "未启用（0 = 不清理）"
		return it
	}
	if hasRunning {
		it.Note = "存在运行中自动任务，已跳过"
		return it
	}
	cutoff := now.AddDate(0, 0, -days)
	if minCutoff := now.Add(-1 * time.Hour); cutoff.After(minCutoff) {
		cutoff = minCutoff
	}
	tempDir, chromeCloneDir := resolveHostTempRuntimeTargets()

	cleanDir := func(parent string, filter func(name string) bool) {
		if strings.TrimSpace(parent) == "" {
			return
		}
		entries, err := os.ReadDir(parent)
		if err != nil {
			return
		}
		for _, e := range entries {
			if filter != nil && !filter(e.Name()) {
				continue
			}
			info, ierr := e.Info()
			if ierr != nil || !info.ModTime().Before(cutoff) {
				continue
			}
			full := filepath.Join(parent, e.Name())
			var sz int64
			if e.IsDir() {
				sz, _ = dirBytesAndFiles(full)
			} else {
				sz = info.Size()
			}
			if dryRun {
				it.Count++
				it.FreedBytes += sz
				continue
			}
			if rmErr := os.RemoveAll(full); rmErr != nil {
				*warnings = append(*warnings, fmt.Sprintf("清理临时目录 %s 失败: %v", e.Name(), rmErr))
				continue
			}
			it.Count++
			it.FreedBytes += sz
		}
	}

	cleanDir(tempDir, isManagedHostTempEntry)
	cleanDir(chromeCloneDir, nil)
	return it
}
