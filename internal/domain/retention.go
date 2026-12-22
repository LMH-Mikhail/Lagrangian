// Package domain 中定义存储占用统计与数据淘汰/清理报告的领域模型（L1 平台内核契约）。
package domain

import "time"

// StorageDirectoryStat 描述单个受管磁盘目录的文件数与字节占用。
type StorageDirectoryStat struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	Path       string `json:"path"`
	Bytes      int64  `json:"bytes"`
	FileCount  int    `json:"file_count"`
	EntryCount int    `json:"entry_count"`
	Exists     bool   `json:"exists"`
}

// StorageTableStat 描述单个 SQLite 核心业务/过程表的当前记录行数。
type StorageTableStat struct {
	Table string `json:"table"`
	Label string `json:"label"`
	Group string `json:"group"` // "process" | "history" | "core"
	Rows  int64  `json:"rows"`
}

// StorageStats 汇总当前实例的 SQLite 文件体积、核心表行数、受管磁盘目录占用与最近一次清理报告。
type StorageStats struct {
	DBPath          string                  `json:"db_path"`
	DBBytes         int64                   `json:"db_bytes"`
	WALBytes        int64                   `json:"wal_bytes"`
	TotalDiskBytes  int64                   `json:"total_disk_bytes"`
	Tables          []StorageTableStat      `json:"tables"`
	Directories     []StorageDirectoryStat  `json:"directories"`
	LastCleanup     *RetentionCleanupReport `json:"last_cleanup,omitempty"`
	MeasuredAt      time.Time               `json:"measured_at"`
}

// RetentionCleanupItem 记录单个数据/磁盘维度的预计或实际清理结果。
type RetentionCleanupItem struct {
	Key           string `json:"key"`
	Label         string `json:"label"`
	Category      string `json:"category"` // "memory" | "database" | "disk"
	RetentionDays int    `json:"retention_days"`
	Enabled       bool   `json:"enabled"`
	Count         int64  `json:"count"`
	FreedBytes    int64  `json:"freed_bytes,omitempty"`
	Note          string `json:"note,omitempty"`
}

// RetentionCleanupReport 汇总一次 Dry-Run 预览或真实数据清理执行的完整结果。
type RetentionCleanupReport struct {
	Trigger        string                 `json:"trigger"` // "preview" | "manual" | "cron"
	DryRun         bool                   `json:"dry_run"`
	StartedAt      time.Time              `json:"started_at"`
	FinishedAt     time.Time              `json:"finished_at"`
	DurationMS     int64                  `json:"duration_ms"`
	TotalRemoved   int64                  `json:"total_removed"`
	TotalFreedByte int64                  `json:"total_freed_bytes"`
	Items          []RetentionCleanupItem `json:"items"`
	Warnings       []string               `json:"warnings,omitempty"`
}
