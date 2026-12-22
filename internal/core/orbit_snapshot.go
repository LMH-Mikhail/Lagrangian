// 本文件负责构建星轨视图（Orbit Visualization）四环全景快照，按任务（Ring 1）、
// 外部跟踪工单（Ring 2）、代码仓库项目（Ring 3）与工作节点/组件（Ring 4）聚合节点与边。
// 关键不变量：外部工单查询采用短 TTL 缓存与过期兜底（Stale Fallback）防上游阻塞，
// 仓库跨来源合并时优先采信 remote_host 默认分支与人工 project_settings 覆盖值。
package core

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/storage"
)

type orbitTrackedIssue struct {
	Key           string
	Title         string
	RemoteState   string
	StateCategory string
	WebURL        string
	ConnectionID  string
}

// --- Orbit Visualization Snapshot ---

// OrbitSnapshot 汇总当前活跃任务、跟踪工单、代码仓库、工作节点与组件状态，
// 生成星轨全景渲染所需的四环节点、拓扑关联边、产品线传播标签及全局统计指标。
func (s *Service) OrbitSnapshot(ctx context.Context) (domain.OrbitSnapshot, error) {
	store, cfg, err := s.requireStore()
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	tasks, err := store.ListTasks(ctx, storage.TaskFilter{IncludeArchived: false})
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	repos, err := store.ListAllRepoBindings(ctx)
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	activeCommits, err := store.CountActiveCommits(ctx)
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	workstations, err := store.ListWorkstationSummaries(ctx, WorkstationOnlineThreshold)
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	remoteLinks, err := store.ListAllRemoteLinks(ctx)
	if err != nil {
		return domain.OrbitSnapshot{}, err
	}
	workspaceRepos, _ := store.ListWorkspaceRepos(ctx, storage.WorkspaceRepoFilter{})
	projectSettings, _ := store.ListProjectSettings(ctx)
	compStatuses := s.liveComponentStatuses(ctx)

	statusColor := map[string]string{}
	statusLabel := map[string]string{}
	for _, st := range cfg.Workflow.TaskStatuses {
		statusColor[st.Key] = st.Color
		statusLabel[st.Key] = st.Label
	}

	nodes := make([]domain.OrbitNode, 0, len(tasks)+len(remoteLinks)+len(workspaceRepos)+len(repos)+len(compStatuses))
	edges := make([]domain.OrbitEdge, 0, len(remoteLinks)+len(repos))
	stats := domain.OrbitStats{
		TotalTasks:            len(tasks),
		BoundRepos:            len(repos),
		ActiveCommits:         activeCommits,
		ConnectedWorkstations: len(workstations),
		TotalComponents:       len(compStatuses),
	}

	issueKeysByTask := map[string][]string{}
	for _, rl := range remoteLinks {
		if rl.RemoteKind != "issue" {
			continue
		}
		if k := strings.ToUpper(strings.TrimSpace(rl.RemoteKey)); k != "" {
			issueKeysByTask[rl.TaskID] = append(issueKeysByTask[rl.TaskID], k)
		}
	}

	// Ring 1: Active / Blocked / Open Tasks
	activeTaskIDs := map[string]bool{}
	taskProductLine := map[string]string{}
	knownProductLines := map[string]string{} // lowercase -> canonical
	for _, t := range tasks {
		cat := cfg.StatusCategory(t.Status)
		if cat == "active" {
			stats.ActiveTasks++
		}
		if cat == "blocked" {
			stats.BlockedTasks++
		}
		if cat == "done" || cat == "paused" {
			continue
		}
		activeTaskIDs[t.ID] = true
		plName, plSource := inferTaskProductLine(t, issueKeysByTask[t.ID])
		taskProductLine[t.ID] = plName
		if plName != "" && plName != "未分组" {
			knownProductLines[strings.ToLower(plName)] = plName
		}
		color := statusColor[t.Status]
		if color == "" {
			color = "#58a6ff"
		}
		subtitle := statusLabel[t.Status]
		if t.NextAction != "" {
			subtitle += " · " + truncateRunes(t.NextAction, 28)
		}
		nodes = append(nodes, domain.OrbitNode{
			ID:       t.ID,
			Ring:     1,
			Kind:     "task",
			Label:    truncateRunes(t.Title, 24),
			Subtitle: subtitle,
			Status:   t.Status,
			Color:    color,
			Meta: map[string]string{
				"task_id":             t.ID,
				"priority":            t.Priority,
				"blocker":             t.Blocker,
				"product_line":        plName,
				"product_line_source": plSource,
				"joined_at":           formatOrbitTime(t.CreatedAt),
			},
		})
	}

	// Ring 2：活跃外部跟踪工单（口径对齐「工单跟踪」：指派给我、非完成态、本地跟进态为 active）。
	// 仅在未启用任何 issue_tracker 连接或所有上游均不可达且无可用缓存时，降级展示本地非终态 remote_links。
	type issueAgg struct {
		nodeID        string
		key           string
		title         string
		remoteState   string
		stateCategory string
		webURL        string
		connectionID  string
		taskIDs       []string
		taskSeen      map[string]bool
	}
	linkedTasksByIssue := map[string][]string{}
	issueJoinedAt := map[string]time.Time{}
	for _, rl := range remoteLinks {
		if rl.RemoteKind != "issue" {
			continue
		}
		key := strings.ToUpper(strings.TrimSpace(rl.RemoteKey))
		if key == "" {
			continue
		}
		if !rl.CreatedAt.IsZero() {
			if prev, ok := issueJoinedAt[key]; !ok || rl.CreatedAt.Before(prev) {
				issueJoinedAt[key] = rl.CreatedAt
			}
		}
		if !activeTaskIDs[rl.TaskID] {
			continue
		}
		linkedTasksByIssue[key] = append(linkedTasksByIssue[key], rl.TaskID)
	}
	if followups, ferr := store.ListIssueFollowups(ctx, "", ""); ferr == nil {
		for _, f := range followups {
			key := strings.ToUpper(strings.TrimSpace(f.IssueKey))
			if key == "" || f.CreatedAt.IsZero() {
				continue
			}
			if prev, ok := issueJoinedAt[key]; !ok || f.CreatedAt.Before(prev) {
				issueJoinedAt[key] = f.CreatedAt
			}
		}
	}

	issueMap := map[string]*issueAgg{}
	issueOrder := []string{}
	addLinkedTasks := func(agg *issueAgg, canon string) {
		for _, tid := range linkedTasksByIssue[canon] {
			if !agg.taskSeen[tid] {
				agg.taskSeen[tid] = true
				agg.taskIDs = append(agg.taskIDs, tid)
				edges = append(edges, domain.OrbitEdge{
					FromID: tid,
					ToID:   agg.nodeID,
					Kind:   "task_issue",
				})
			}
		}
	}

	liveIssues, hasEnabledTracker, liveOK := s.loadOrbitActiveTrackedIssues(ctx, store)
	if hasEnabledTracker && liveOK {
		for _, item := range liveIssues {
			key := strings.TrimSpace(item.Key)
			if key == "" {
				continue
			}
			canon := strings.ToUpper(key)
			if _, exists := issueMap[canon]; exists {
				continue
			}
			agg := &issueAgg{
				nodeID:        "issue:" + key,
				key:           key,
				title:         item.Title,
				remoteState:   item.RemoteState,
				stateCategory: item.StateCategory,
				webURL:        item.WebURL,
				connectionID:  item.ConnectionID,
				taskSeen:      map[string]bool{},
			}
			issueMap[canon] = agg
			issueOrder = append(issueOrder, canon)
			addLinkedTasks(agg, canon)
		}
	} else {
		for _, rl := range remoteLinks {
			if !activeTaskIDs[rl.TaskID] || rl.RemoteKind != "issue" {
				continue
			}
			if isTerminalIssueState(rl.RemoteState, rl.StateCategory) {
				continue
			}
			key := strings.TrimSpace(rl.RemoteKey)
			if key == "" {
				continue
			}
			canon := strings.ToUpper(key)
			agg, ok := issueMap[canon]
			if !ok {
				agg = &issueAgg{
					nodeID:        "issue:" + key,
					key:           key,
					title:         rl.Title,
					remoteState:   rl.RemoteState,
					stateCategory: rl.StateCategory,
					webURL:        rl.WebURL,
					connectionID:  rl.ConnectionID,
					taskSeen:      map[string]bool{},
				}
				issueMap[canon] = agg
				issueOrder = append(issueOrder, canon)
			}
			addLinkedTasks(agg, canon)
		}
	}
	sort.Strings(issueOrder)
	for _, canon := range issueOrder {
		agg := issueMap[canon]
		firstTask := ""
		if len(agg.taskIDs) > 0 {
			firstTask = agg.taskIDs[0]
		}
		meta := map[string]string{
			"issue_key":   agg.key,
			"remote_kind": "issue",
			"web_url":     agg.webURL,
			"task_id":     firstTask,
			"task_ids":    strings.Join(agg.taskIDs, ","),
		}
		if agg.stateCategory != "" {
			meta["state_category"] = agg.stateCategory
		}
		if agg.connectionID != "" {
			meta["connection_id"] = agg.connectionID
		}
		if jt, ok := issueJoinedAt[canon]; ok && !jt.IsZero() {
			meta["joined_at"] = formatOrbitTime(jt)
		}
		nodes = append(nodes, domain.OrbitNode{
			ID:       agg.nodeID,
			Ring:     2,
			Kind:     "issue",
			Label:    truncateRunes(agg.key, 20),
			Subtitle: truncateRunes(agg.title, 32),
			Status:   agg.remoteState,
			Color:    "#f59e0b",
			Meta:     meta,
		})
	}

	// Ring 3：全量项目节点（合并 workspace_repos 目录与任务 repo_bindings，并推导默认主分支）。
	// shortOwner 记录短仓名到规范键的映射；若跨组织/命名空间出现同名仓库，则置为空串标记歧义，禁止短名误合并。
	type projectAgg struct {
		nodeID              string
		canonKey            string
		name                string
		defaultBranch       string
		defaultBranchSource string
		hasRemoteDefault    bool
		repoPath            string
		sourceMode          string
		webURL              string
		status              string
		dirty               bool
		branchSet           map[string]bool
		joinedAt            time.Time
	}
	projectMap := map[string]*projectAgg{}
	aliasToCanon := map[string]string{}
	shortOwner := map[string]string{} // short repo name -> canonKey (empty string if ambiguous across orgs)
	projectOrder := []string{}
	registerProjectAliases := func(canon, name, remoteURL, webURL string) {
		aliasToCanon[canon] = canon
		if nl := strings.ToLower(strings.TrimSpace(name)); nl != "" {
			aliasToCanon[nl] = canon
		}
		for _, u := range []string{remoteURL, webURL} {
			if rp := extractGitRemoteRepoPath(u); rp != "" {
				aliasToCanon[rp] = canon
				if sn := shortRepoName(rp); sn != "" {
					if prev, ok := shortOwner[sn]; !ok {
						shortOwner[sn] = canon
					} else if prev != canon {
						shortOwner[sn] = "" // ambiguous across different repos
					}
				}
			}
		}
		if sn := shortRepoName(canon); sn != "" {
			if prev, ok := shortOwner[sn]; !ok {
				shortOwner[sn] = canon
			} else if prev != canon {
				shortOwner[sn] = ""
			}
		}
	}
	ensureProject := func(name, repoPath, remoteURL, webURL string) *projectAgg {
		n := strings.TrimSpace(name)
		if n == "" && strings.TrimSpace(repoPath) != "" {
			n = filepath.Base(strings.TrimRight(strings.TrimSpace(repoPath), "/"))
		}
		if n == "" {
			return nil
		}
		candidates := []string{strings.ToLower(n)}
		mirrorSlug, mirrorShort := normalizeMirrorRepoIdentity(n, repoPath)
		if mirrorSlug != "" {
			candidates = append(candidates, strings.ToLower(mirrorSlug))
		}
		if rp := extractGitRemoteRepoPath(remoteURL); rp != "" {
			candidates = append(candidates, rp)
		}
		if wp := extractGitRemoteRepoPath(webURL); wp != "" {
			candidates = append(candidates, wp)
		}
		for _, c := range candidates {
			if target, ok := aliasToCanon[c]; ok {
				if p, exists := projectMap[target]; exists {
					registerProjectAliases(target, n, remoteURL, webURL)
					return p
				}
			}
		}
		// 兜底短名匹配：仅当短仓名在全局无跨命名空间冲突（shortOwner 非空）时才合并，防止不同组织同名仓串扰。
		shortLookup := shortRepoName(strings.ToLower(n))
		if mirrorShort != "" {
			shortLookup = strings.ToLower(mirrorShort)
		}
		if shortLookup != "" {
			if target := shortOwner[shortLookup]; target != "" {
				if p, exists := projectMap[target]; exists {
					registerProjectAliases(target, n, remoteURL, webURL)
					return p
				}
			}
		}
		if mirrorShort != "" && strings.Contains(repoPath, "repo-mirrors") {
			n = mirrorShort
		}

		canon := strings.ToLower(n)
		p := &projectAgg{
			nodeID:              "project:" + canon,
			canonKey:            canon,
			name:                n,
			defaultBranch:       "main",
			defaultBranchSource: "auto",
			repoPath:            strings.TrimSpace(repoPath),
			status:              "ready",
			branchSet:           map[string]bool{},
		}
		projectMap[canon] = p
		projectOrder = append(projectOrder, canon)
		registerProjectAliases(canon, n, remoteURL, webURL)
		return p
	}
	addCandidateBranch := func(p *projectAgg, raw string) {
		b := strings.TrimSpace(raw)
		if b == "" {
			return
		}
		b = strings.TrimPrefix(b, "origin/")
		if b != "" && b != "HEAD" {
			p.branchSet[b] = true
		}
	}

	for _, wr := range workspaceRepos {
		p := ensureProject(wr.Name, wr.RepoPath, wr.RemoteURL, wr.WebURL)
		if p == nil {
			continue
		}
		mode := wr.SourceMode
		if mode == "" {
			if strings.HasPrefix(wr.WorkstationID, "remote:") {
				mode = "remote_host"
			} else if strings.HasPrefix(wr.WorkstationID, "local:") {
				mode = "server_local"
			} else {
				mode = "workstation"
			}
		}
		inferred := inferOrbitMainBranch(wr)
		if mode == "remote_host" {
			p.defaultBranch = inferred
			p.hasRemoteDefault = true
		} else if !p.hasRemoteDefault {
			p.defaultBranch = inferred
		}
		addCandidateBranch(p, wr.Branch)
		for _, lb := range wr.LocalBranches {
			addCandidateBranch(p, lb)
		}
		for _, rb := range wr.RemoteBranches {
			addCandidateBranch(p, rb)
		}
		if wr.RepoPath != "" {
			p.repoPath = wr.RepoPath
		}
		p.sourceMode = mode
		if wr.WebURL != "" {
			p.webURL = wr.WebURL
		}
		if wr.Dirty {
			p.dirty = true
			p.status = "dirty"
		} else if p.sourceMode == "remote_host" && p.status == "ready" {
			p.status = "remote"
		}
		for _, ts := range []time.Time{wr.SyncedAt, wr.UpdatedAt} {
			if !ts.IsZero() && (p.joinedAt.IsZero() || ts.Before(p.joinedAt)) {
				p.joinedAt = ts
			}
		}
	}

	seenTaskProjEdge := map[string]bool{}
	for _, r := range repos {
		p := ensureProject(r.RepoName, r.RepoPath, r.RemoteURL, "")
		if p == nil {
			continue
		}
		if !r.CreatedAt.IsZero() && (p.joinedAt.IsZero() || r.CreatedAt.Before(p.joinedAt)) {
			p.joinedAt = r.CreatedAt
		}
		if p.repoPath == "" && r.RepoPath != "" {
			p.repoPath = r.RepoPath
		}
		addCandidateBranch(p, r.BranchName)
		if !p.hasRemoteDefault && p.defaultBranch == "main" && strings.EqualFold(strings.TrimSpace(r.BranchName), "master") {
			p.defaultBranch = "master"
		}
		if !activeTaskIDs[r.TaskID] {
			continue
		}
		br := strings.TrimSpace(r.BranchName)
		edgeKey := r.TaskID + "|" + p.nodeID + "|" + br
		if seenTaskProjEdge[edgeKey] {
			continue
		}
		seenTaskProjEdge[edgeKey] = true
		edges = append(edges, domain.OrbitEdge{
			FromID: r.TaskID,
			ToID:   p.nodeID,
			Kind:   "task_project",
			Branch: br,
		})
	}

	sort.Strings(projectOrder)
	for _, canon := range projectOrder {
		p := projectMap[canon]
		// 人工在 project_settings 中锁定的项目主分支优先级最高，覆盖远端与自动推导结果。
		if ps, ok := projectSettings[canon]; ok && strings.TrimSpace(ps.DefaultBranch) != "" {
			p.defaultBranch = strings.TrimSpace(ps.DefaultBranch)
			p.defaultBranchSource = "manual"
			addCandidateBranch(p, p.defaultBranch)
		}
		branchList := make([]string, 0, len(p.branchSet))
		for b := range p.branchSet {
			branchList = append(branchList, b)
		}
		sort.Strings(branchList)
		if len(branchList) > 200 {
			branchList = branchList[:200]
		}
		color := "#38bdf8"
		if p.dirty {
			color = "#f59e0b"
		} else if p.sourceMode == "remote_host" {
			color = "#818cf8"
		}
		nodes = append(nodes, domain.OrbitNode{
			ID:       p.nodeID,
			Ring:     3,
			Kind:     "project",
			Label:    p.name,
			Subtitle: p.defaultBranch,
			Status:   p.status,
			Color:    color,
			Meta: map[string]string{
				"repo_name":             p.name,
				"repo_path":             p.repoPath,
				"repo_group":            inferRepoGroup(p.repoPath),
				"default_branch":        p.defaultBranch,
				"default_branch_source": p.defaultBranchSource,
				"branches":              strings.Join(branchList, ","),
				"source_mode":           p.sourceMode,
				"web_url":               p.webURL,
				"joined_at":             formatOrbitTime(p.joinedAt),
			},
		})
	}

	// Ring 4: Connected Workstation Nodes + Pluggable Components
	compJoinedAt := map[string]time.Time{}
	if conns, cerr := store.ListConnections(ctx, ""); cerr == nil {
		for _, cn := range conns {
			if !cn.CreatedAt.IsZero() {
				compJoinedAt[cn.ID] = cn.CreatedAt
			}
		}
	}
	if kbs, kerr := store.ListKnowledgeBases(ctx); kerr == nil {
		for _, kb := range kbs {
			if !kb.CreatedAt.IsZero() {
				compJoinedAt[kb.ID] = kb.CreatedAt
			}
		}
	}
	for _, ws := range workstations {
		color := "#64748b"
		status := "offline"
		if ws.Online {
			color = "#38bdf8"
			status = "online"
		}
		nodes = append(nodes, domain.OrbitNode{
			ID:       "workstation:" + ws.ID,
			Ring:     4,
			Kind:     "component",
			Label:    ws.Name,
			Subtitle: fmt.Sprintf("%s/%s · %d 条对话索引", ws.OS, ws.Arch, ws.ThreadCount),
			Status:   status,
			Color:    color,
			Meta: map[string]string{
				"kind":           "workstation",
				"workstation_id": ws.ID,
				"os":             ws.OS,
				"arch":           ws.Arch,
				"agent_version":  ws.AgentVersion,
				"joined_at":      formatOrbitTime(ws.CreatedAt),
			},
		})
	}
	for _, c := range compStatuses {
		if c.Enabled {
			stats.EnabledComponents++
		}
		color := "#475569"
		switch c.State {
		case components.HealthReady:
			color = "#34d399"
		case components.HealthPlanned:
			color = "#a78bfa"
		case components.HealthDegraded:
			color = "#fb923c"
		}
		meta := map[string]string{
			"kind":   string(c.Kind),
			"driver": c.Driver,
		}
		if jt, ok := compJoinedAt[c.ID]; ok && !jt.IsZero() {
			meta["joined_at"] = formatOrbitTime(jt)
		}
		nodes = append(nodes, domain.OrbitNode{
			ID:       c.ID,
			Ring:     4,
			Kind:     "component",
			Label:    c.Name,
			Subtitle: c.Detail,
			Status:   string(c.State),
			Color:    color,
			Meta:     meta,
		})
	}

	// 将 Ring 1 任务的产品线归属沿关联边传播到 Ring 2 工单与 Ring 3 仓库，便于前端按产品线联动高亮。
	nodeProductLines := map[string]map[string]bool{}
	addNodePL := func(nodeID, pl string) {
		if nodeID == "" || pl == "" {
			return
		}
		if nodeProductLines[nodeID] == nil {
			nodeProductLines[nodeID] = map[string]bool{}
		}
		nodeProductLines[nodeID][pl] = true
	}
	for _, e := range edges {
		if pl := taskProductLine[e.FromID]; pl != "" {
			addNodePL(e.ToID, pl)
		}
	}
	for i := range nodes {
		if nodes[i].Ring != 2 && nodes[i].Ring != 3 {
			continue
		}
		if nodes[i].Meta == nil {
			nodes[i].Meta = map[string]string{}
		}
		if nodes[i].Ring == 2 && len(nodeProductLines[nodes[i].ID]) == 0 {
			if ik := strings.TrimSpace(nodes[i].Meta["issue_key"]); ik != "" {
				if dash := strings.IndexByte(ik, '-'); dash > 0 {
					prefix := strings.ToLower(ik[:dash])
					if canon, ok := knownProductLines[prefix]; ok {
						addNodePL(nodes[i].ID, canon)
					}
				}
			}
		}
		if set := nodeProductLines[nodes[i].ID]; len(set) > 0 {
			pls := make([]string, 0, len(set))
			for pl := range set {
				pls = append(pls, pl)
			}
			sort.Strings(pls)
			nodes[i].Meta["product_lines"] = strings.Join(pls, ",")
		}
	}

	return domain.OrbitSnapshot{
		CenterLabel: "Lagrangian Core",
		Mode:        cfg.Server.Mode,
		HostOS:      runtime.GOOS + "/" + runtime.GOARCH,
		Nodes:       nodes,
		Edges:       edges,
		Stats:       stats,
	}, nil
}

var (
	reBracketedProductPrefix = regexp.MustCompile(`^[\[\(【（]([A-Za-z][A-Za-z0-9_-]{1,15})[\]\)】）]`)
	reColonProductPrefix     = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_-]{1,15})\s*[:：]\s*`)
	reVersionedProductPrefix = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_-]{1,15}?)(?:\s*v?\d+\.\d+)`)
	rePureLatinWord          = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{1,23}$`)
)

func inferTaskProductLine(t domain.Task, linkedIssueKeys []string) (string, string) {
	if manual := strings.TrimSpace(t.ProductLine); manual != "" {
		return manual, "manual"
	}
	if t.AutoScope != nil && len(t.AutoScope.IssuePrefixes) > 0 {
		if p := strings.ToUpper(strings.TrimSpace(t.AutoScope.IssuePrefixes[0])); p != "" {
			return p, "auto"
		}
	}
	title := strings.TrimSpace(t.Title)
	for _, re := range []*regexp.Regexp{reBracketedProductPrefix, reColonProductPrefix, reVersionedProductPrefix} {
		if m := re.FindStringSubmatch(title); len(m) == 2 {
			tok := strings.TrimRight(m[1], "-_")
			if tok != "" {
				return tok, "auto"
			}
		}
	}
	if rePureLatinWord.MatchString(title) {
		return title, "auto"
	}
	for _, k := range linkedIssueKeys {
		if isPlaceholderIssueKey(k) {
			continue
		}
		if dash := strings.IndexByte(k, '-'); dash > 0 {
			return strings.ToUpper(k[:dash]), "auto"
		}
	}
	return "未分组", "auto"
}

func inferRepoGroup(repoPath string) string {
	p := strings.Trim(strings.TrimSpace(repoPath), "/")
	if p == "" || strings.HasPrefix(repoPath, "/") {
		return "local"
	}
	if slash := strings.IndexByte(p, '/'); slash > 0 {
		return p[:slash]
	}
	return "default"
}

func inferOrbitMainBranch(r domain.WorkspaceRepo) string {
	if (r.SourceMode == "remote_host" || strings.HasPrefix(r.WorkstationID, "remote:")) && strings.TrimSpace(r.Branch) != "" {
		return strings.TrimSpace(r.Branch)
	}
	candidates := make([]string, 0, len(r.RemoteBranches)+len(r.LocalBranches))
	candidates = append(candidates, r.RemoteBranches...)
	candidates = append(candidates, r.LocalBranches...)
	for _, want := range []string{"main", "master"} {
		for _, b := range candidates {
			clean := strings.TrimSpace(b)
			if clean == want || strings.HasSuffix(clean, "/"+want) {
				return want
			}
		}
	}
	if strings.TrimSpace(r.Branch) != "" {
		return strings.TrimSpace(r.Branch)
	}
	return "main"
}

func (s *Service) invalidateOrbitIssuesCache() {
	s.mu.Lock()
	s.orbitIssuesAt = time.Time{}
	s.mu.Unlock()
}

// loadOrbitActiveTrackedIssues 拉取星轨 Ring 2 所需的活跃跟踪工单。
// 采用 15s 内存缓存避免高频刷新打爆上游工单系统；网络查询在释放 s.mu 读锁后执行，
// 若全部上游查询失败且存在旧缓存，则降级返回过期缓存以保持视图连续性。
func (s *Service) loadOrbitActiveTrackedIssues(ctx context.Context, store *storage.Store) ([]orbitTrackedIssue, bool, bool) {
	conns, err := store.ListConnections(ctx, "issue_tracker")
	if err != nil {
		return nil, false, false
	}
	var enabled []domain.IntegrationConnection
	for _, c := range conns {
		if c.Enabled {
			enabled = append(enabled, c)
		}
	}
	if len(enabled) == 0 {
		return nil, false, false
	}

	s.mu.RLock()
	if !s.orbitIssuesAt.IsZero() && time.Since(s.orbitIssuesAt) < orbitIssuesCacheTTL {
		cached := append([]orbitTrackedIssue(nil), s.orbitIssuesCache...)
		s.mu.RUnlock()
		return cached, true, true
	}
	stale := append([]orbitTrackedIssue(nil), s.orbitIssuesCache...)
	hasStale := !s.orbitIssuesAt.IsZero()
	s.mu.RUnlock()

	var out []orbitTrackedIssue
	seen := map[string]bool{}
	anyOK := false
	for _, conn := range enabled {
		qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		issues, qErr := s.SearchIssues(qCtx, conn.ID, components.IssueQuery{
			Assignee:    "me",
			ExcludeDone: true,
		})
		cancel()
		if qErr != nil {
			continue
		}
		anyOK = true
		for _, item := range issues {
			if item.LocalState != "active" {
				continue
			}
			key := strings.TrimSpace(item.Key)
			canon := strings.ToUpper(key)
			if key == "" || seen[canon] {
				continue
			}
			seen[canon] = true
			out = append(out, orbitTrackedIssue{
				Key:           key,
				Title:         item.Title,
				RemoteState:   item.Status,
				StateCategory: item.StatusCategory,
				WebURL:        item.WebURL,
				ConnectionID:  conn.ID,
			})
		}
	}
	if anyOK {
		s.mu.Lock()
		s.orbitIssuesCache = append([]orbitTrackedIssue(nil), out...)
		s.orbitIssuesAt = time.Now()
		s.mu.Unlock()
		return out, true, true
	}
	// 全部上游请求失败时若存在历史缓存则降级返回过期数据，避免上游瞬断导致星轨工单环闪烁清空。
	if hasStale {
		return stale, true, true
	}
	return nil, true, false
}

// isTerminalIssueState 优先依据 L2 工单适配器归一化的协议中性分类（done / in_progress / todo）
// 判断工单是否终态，仅对历史缺省字段回退到通用英文状态名。
func isTerminalIssueState(state, stateCategory string) bool {
	switch strings.ToLower(strings.TrimSpace(stateCategory)) {
	case "done":
		return true
	case "todo", "in_progress":
		return false
	}
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "done", "closed", "resolved", "verified", "rejected", "canceled", "cancelled", "won't fix", "wontfix":
		return true
	default:
		return false
	}
}

// extractGitRemoteRepoPath 将 HTTPS / SSH / SCP 风格的 Git 远端地址归一化为小写 "group/repo" 路径（去除 .git 后缀）。
func extractGitRemoteRepoPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".git")
	if idx := strings.Index(s, "://"); idx >= 0 {
		rest := s[idx+3:]
		slash := strings.Index(rest, "/")
		if slash < 0 {
			return ""
		}
		s = rest[slash+1:]
	} else if colon := strings.Index(s, ":"); colon >= 0 && strings.Contains(s[:colon], "@") {
		s = s[colon+1:]
	}
	s = strings.Trim(strings.ToLower(strings.TrimSpace(s)), "/")
	if !strings.Contains(s, "/") {
		return ""
	}
	return s
}

func formatOrbitTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func shortRepoName(pathOrName string) string {
	s := strings.Trim(strings.TrimSpace(pathOrName), "/")
	s = strings.TrimSuffix(s, ".git")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

// normalizeMirrorRepoIdentity 从托管 repo-mirrors 目录名中还原原始 "group/repo" 路径与短仓名
// （镜像目录会将路径分隔符 "/" 编码为 "__"，例如 ".../repo-mirrors/org__service" -> "org/service", "service"）。
func normalizeMirrorRepoIdentity(name, repoPath string) (slug string, shortName string) {
	raw := strings.TrimSpace(name)
	if raw == "" && strings.TrimSpace(repoPath) != "" {
		raw = filepath.Base(strings.TrimRight(strings.TrimSpace(repoPath), "/"))
	}
	if !strings.Contains(raw, "__") {
		return "", ""
	}
	parts := strings.Split(raw, "__")
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) < 2 {
		return "", ""
	}
	return strings.Join(clean, "/"), clean[len(clean)-1]
}
