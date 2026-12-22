// integrations_kb.go 定义外部系统集成连接（CodeHost / IssueTracker）、远端关联对象、
// 本地工单跟进状态以及知识库（本地目录/远端 Git 镜像）文档与图谱领域模型。
// 安全红线：IntegrationConnection 与 KnowledgeBase 均仅保存 SecretRef（json:"-"），严禁明文凭据出库或序列化。
package domain

import "time"

// IntegrationConnection 存储外部代码托管（CodeHost）或工单系统（IssueTracker）的连接元数据。
// 零明文凭据原则：原始 Token/密码统一托管在 platform/secrets，此处仅持久化 SecretRef 引用键。
type IntegrationConnection struct {
	ID            string            `json:"id"`
	Kind          string            `json:"kind"`      // "code_host" | "issue_tracker"
	Driver        string            `json:"driver"`    // "gitlab" | "jira"
	Name          string            `json:"name"`
	BaseURL       string            `json:"base_url"`
	AuthType      string            `json:"auth_type"` // "pat" | "basic"
	Username      string            `json:"username"`
	SecretRef     string            `json:"-"`
	HasSecret     bool              `json:"has_secret"`
	Options       map[string]string `json:"options"` // e.g. inspection_statuses, author_aliases, default_project
	Enabled       bool              `json:"enabled"`
	LastCheckedAt string            `json:"last_checked_at"`
	LastError     string            `json:"last_error"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
}

// RemoteLink 表示本地任务与外部工单（issue）或合并请求（merge_request）的双向映射及归一化状态。
type RemoteLink struct {
	ID            string    `json:"id"`
	TaskID        string    `json:"task_id"`
	ConnectionID  string    `json:"connection_id"`
	RemoteKind    string    `json:"remote_kind"` // "issue" | "merge_request"
	RemoteKey     string    `json:"remote_key"`
	Title         string    `json:"title"`
	RemoteState   string    `json:"remote_state"`
	StateCategory string    `json:"state_category,omitempty"` // normalized: "todo" | "in_progress" | "done"
	WebURL         string    `json:"web_url"`
	SyncedAt       time.Time `json:"synced_at"`
	StateChangedAt time.Time `json:"state_changed_at,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// IssueFollowup 记录仅存于本地的工单跟进状态（如暂缓、待复测、已验证），不会反向改写外部工单系统。
type IssueFollowup struct {
	ID           string    `json:"id"`
	ConnectionID string    `json:"connection_id"`
	IssueKey     string    `json:"issue_key"`
	Title        string    `json:"title"`
	WebURL       string    `json:"web_url"`
	RemoteState  string    `json:"remote_state"`
	LocalState   string    `json:"local_state"` // "active" | "paused" | "pending_retest" | "verified"
	Reason       string    `json:"reason"`
	Revision     string    `json:"revision"`
	UpdatedAt    time.Time `json:"updated_at"`
	CreatedAt    time.Time `json:"created_at"`
}

// KnowledgeBase 表示一个受管知识库来源（本地目录或远端 Git 仓库只读镜像）。
type KnowledgeBase struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	SourceType    string    `json:"source_type"` // "local_dir" | "remote_git"
	Location      string    `json:"location"`
	Branch        string    `json:"branch"`
	SecretRef     string    `json:"-"`
	HasSecret     bool      `json:"has_secret"`
	ReadOnly      bool      `json:"readonly"`
	MirrorDir     string    `json:"mirror_dir,omitempty"`
	LastCommitSHA string    `json:"last_commit_sha"`
	LastSyncedAt  string    `json:"last_synced_at"`
	LastError     string    `json:"last_error"`
	DocCount      int       `json:"doc_count"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// KnowledgeDoc 表示知识库中已建索引的单篇文档元信息与内容指纹。
type KnowledgeDoc struct {
	ID            string    `json:"id"`
	KBID          string    `json:"kb_id"`
	RelPath       string    `json:"rel_path"`
	Title         string    `json:"title"`
	ContentSHA256 string    `json:"content_sha256"`
	SizeBytes     int64     `json:"size_bytes"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// KnowledgeDocContent 聚合文档元信息与 Markdown 原始正文。
type KnowledgeDocContent struct {
	Doc     KnowledgeDoc `json:"doc"`
	Content string       `json:"content"`
}

// KnowledgeSearchHit 表示知识库全文检索命中的单条文档及高亮片段。
type KnowledgeSearchHit struct {
	DocID   string `json:"doc_id"`
	KBID    string `json:"kb_id"`
	KBName  string `json:"kb_name"`
	RelPath string `json:"rel_path"`
	Title   string `json:"title"`
	Snippet string `json:"snippet"`
}

// KnowledgeGraphNode 表示知识库双向链接图谱中的单个文档节点及出入度统计。
type KnowledgeGraphNode struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Group    string `json:"group"`
	Degree   int    `json:"degree"`
	InLinks  int    `json:"in_links"`
	OutLinks int    `json:"out_links"`
}

// KnowledgeGraphEdge 表示知识库文档之间的有向引用边。
type KnowledgeGraphEdge struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// KnowledgeGraph 汇总单个知识库的文档引用图谱与目录分组信息。
type KnowledgeGraph struct {
	KBID   string               `json:"kb_id"`
	KBName string               `json:"kb_name"`
	Nodes  []KnowledgeGraphNode `json:"nodes"`
	Edges  []KnowledgeGraphEdge `json:"edges"`
	Groups []string             `json:"groups"`
}
