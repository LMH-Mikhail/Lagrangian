// Package agentclient implements the cross-platform workstation sync runner
// used by the lagrangian-agent binary to push redacted Codex/Antigravity
// conversation indexes and Git branch/commit snapshots to a remote lagrangian-server.
package agentclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource"
	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource/antigravity"
	"github.com/lagrangian-dev/lagrangian/internal/components/agentsource/codex"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
	"github.com/lagrangian-dev/lagrangian/internal/gitops"
)

const AgentVersion = "0.3.0"

// SourceConfig holds per-source CLI or YAML configuration matching the
// server's WorkstationAgentSource model.
type SourceConfig struct {
	Driver        string `yaml:"driver" json:"driver"` // "codex" | "antigravity"
	Name          string `yaml:"name" json:"name"`
	BaseDir       string `yaml:"base_dir" json:"base_dir"`
	Enabled       bool   `yaml:"enabled" json:"enabled"`
	RedactSecrets bool   `yaml:"redact_secrets" json:"redact_secrets"`
	MaxThreads    int    `yaml:"max_threads" json:"max_threads"`
}

// SourceSyncStat reports the per-source scan outcome for terminal logging.
type SourceSyncStat struct {
	Driver         string `json:"driver"`
	Name           string `json:"name"`
	EffectiveDir   string `json:"effective_dir"`
	Enabled        bool   `json:"enabled"`
	RedactSecrets  bool   `json:"redact_secrets"`
	MaxThreads     int    `json:"max_threads"`
	ThreadsScanned int    `json:"threads_scanned"`
	Error          string `json:"error,omitempty"`
}

// SyncDetail enriches WorkstationSyncResult with client-side per-source scan stats.
type SyncDetail struct {
	Result                  domain.WorkstationSyncResult
	ConfigOrigin            string // "server" | "cli_init" | "cli_override"
	SourceStats             []SourceSyncStat
	ThreadsSkippedUnchanged int
}

// SyncState retains per-thread content fingerprints across daemon sync ticks
// so unchanged threads are skipped instead of re-uploading full transcripts
// every minute, with periodic full reconciliation as a safety net.
type SyncState struct {
	ThreadFingerprints map[string]string
	LastFullSyncAt     time.Time
	FullSyncInterval   time.Duration
}

func NewSyncState() *SyncState {
	return &SyncState{
		ThreadFingerprints: map[string]string{},
		FullSyncInterval:   30 * time.Minute,
	}
}

func threadSyncKey(t domain.PushedAgentThread) string {
	return strings.ToLower(strings.TrimSpace(t.Source)) + "|" + strings.TrimSpace(t.ExternalID)
}

func threadFingerprint(t domain.PushedAgentThread) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%d|%v|%s|%s|%s|%d|%d",
		strings.ToLower(strings.TrimSpace(t.Source)),
		strings.TrimSpace(t.ExternalID),
		t.UpdatedAt.UTC().Format(time.RFC3339Nano),
		t.MessageCount,
		t.Redacted,
		t.Title,
		t.Workspace,
		t.Summary,
		len(t.Evidence),
		len(t.Messages),
	)
	if n := len(t.Messages); n > 0 {
		last := t.Messages[n-1]
		fmt.Fprintf(h, "|m:%d:%s:%d:%s", last.Seq, last.Role, len(last.Content), last.OccurredAt.UTC().Format(time.RFC3339Nano))
	}
	if n := len(t.Evidence); n > 0 {
		last := t.Evidence[n-1]
		fmt.Fprintf(h, "|e:%s:%d:%d", last.Kind, len(last.Title), len(last.Snippet))
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

type Config struct {
	ServerURL            string         `yaml:"server_url" json:"server_url"`
	Token                string         `yaml:"token" json:"token"`
	WorkstationID        string         `yaml:"workstation_id" json:"workstation_id"`
	Name                 string         `yaml:"name" json:"name"`
	Sources              []SourceConfig `yaml:"sources,omitempty" json:"sources,omitempty"`
	SelectedDrivers      []string       `yaml:"selected_drivers,omitempty" json:"selected_drivers,omitempty"`
	CodexName            string         `yaml:"codex_name" json:"codex_name"`
	CodexDir             string         `yaml:"codex_dir" json:"codex_dir"`
	CodexRedact          *bool          `yaml:"codex_redact,omitempty" json:"codex_redact,omitempty"`
	CodexMaxThreads      int            `yaml:"codex_max_threads" json:"codex_max_threads"`
	AntigravityName      string         `yaml:"antigravity_name" json:"antigravity_name"`
	AntigravityDir       string         `yaml:"antigravity_dir" json:"antigravity_dir"`
	AntigravityRedact    *bool          `yaml:"antigravity_redact,omitempty" json:"antigravity_redact,omitempty"`
	AntigravityMaxThread int            `yaml:"antigravity_max_threads" json:"antigravity_max_threads"`
	EnableCodex          bool           `yaml:"enable_codex" json:"enable_codex"`
	EnableAnti           bool           `yaml:"enable_antigravity" json:"enable_antigravity"`
	OverrideSources      bool           `yaml:"override_sources" json:"override_sources"`
	RepoPaths            []string       `yaml:"repos" json:"repos"`
	WorkspaceRoots       []string       `yaml:"workspace_roots" json:"workspace_roots"`
	ScanDepth            int            `yaml:"scan_depth" json:"scan_depth"`
	ExcludeNames         []string       `yaml:"exclude_names" json:"exclude_names"`
	MaxThreads           int            `yaml:"max_threads" json:"max_threads"`
	Interval             time.Duration  `yaml:"interval" json:"interval"`
}

func (c *Config) Normalize() {
	c.ServerURL = strings.TrimRight(strings.TrimSpace(c.ServerURL), "/")
	c.Token = strings.TrimSpace(c.Token)
	hostname, _ := os.Hostname()
	if strings.TrimSpace(hostname) == "" {
		hostname = "workstation"
	}
	if strings.TrimSpace(c.WorkstationID) == "" {
		c.WorkstationID = "ws:" + strings.ToLower(strings.TrimSpace(hostname))
	}
	if strings.TrimSpace(c.Name) == "" {
		c.Name = hostname
	}
	if c.MaxThreads <= 0 {
		c.MaxThreads = 60
	}
}

// BuildInitialSources derives the workstation's initial AgentSource list from
// explicit Sources (YAML), SelectedDrivers (--sources), or per-driver flags.
func BuildInitialSources(cfg Config) []domain.WorkstationAgentSource {
	cfg.Normalize()

	// 1. Explicit YAML sources list takes precedence when provided.
	if len(cfg.Sources) > 0 {
		out := make([]domain.WorkstationAgentSource, 0, len(cfg.Sources))
		for _, sc := range cfg.Sources {
			drv := strings.ToLower(strings.TrimSpace(sc.Driver))
			if drv != "codex" && drv != "antigravity" {
				continue
			}
			name := strings.TrimSpace(sc.Name)
			if name == "" {
				if drv == "codex" {
					name = "Codex"
				} else {
					name = "Antigravity"
				}
			}
			maxT := sc.MaxThreads
			if maxT <= 0 {
				maxT = cfg.MaxThreads
			}
			out = append(out, domain.WorkstationAgentSource{
				WorkstationID: cfg.WorkstationID,
				Driver:        drv,
				Name:          name,
				BaseDir:       strings.TrimSpace(sc.BaseDir),
				Enabled:       sc.Enabled,
				RedactSecrets: sc.RedactSecrets,
				MaxThreads:    maxT,
			})
		}
		if len(out) > 0 {
			return out
		}
	}

	includeCodex := true
	includeAnti := true
	if len(cfg.SelectedDrivers) > 0 {
		includeCodex = false
		includeAnti = false
		for _, d := range cfg.SelectedDrivers {
			switch strings.ToLower(strings.TrimSpace(d)) {
			case "codex":
				includeCodex = true
			case "antigravity":
				includeAnti = true
			}
		}
	}

	out := make([]domain.WorkstationAgentSource, 0, 2)
	if includeCodex {
		name := strings.TrimSpace(cfg.CodexName)
		if name == "" {
			name = "Codex"
		}
		redact := false
		if cfg.CodexRedact != nil {
			redact = *cfg.CodexRedact
		}
		maxT := cfg.CodexMaxThreads
		if maxT <= 0 {
			maxT = cfg.MaxThreads
		}
		out = append(out, domain.WorkstationAgentSource{
			WorkstationID: cfg.WorkstationID,
			Driver:        "codex",
			Name:          name,
			BaseDir:       strings.TrimSpace(cfg.CodexDir),
			Enabled:       cfg.EnableCodex,
			RedactSecrets: redact,
			MaxThreads:    maxT,
		})
	}
	if includeAnti {
		name := strings.TrimSpace(cfg.AntigravityName)
		if name == "" {
			name = "Antigravity"
		}
		redact := false
		if cfg.AntigravityRedact != nil {
			redact = *cfg.AntigravityRedact
		}
		maxT := cfg.AntigravityMaxThread
		if maxT <= 0 {
			maxT = cfg.MaxThreads
		}
		out = append(out, domain.WorkstationAgentSource{
			WorkstationID: cfg.WorkstationID,
			Driver:        "antigravity",
			Name:          name,
			BaseDir:       strings.TrimSpace(cfg.AntigravityDir),
			Enabled:       cfg.EnableAnti,
			RedactSecrets: redact,
			MaxThreads:    maxT,
		})
	}
	return out
}

// FetchRemoteSources pulls the server-authoritative source list for this
// workstation. Returns (sources, foundOnServer, err).
func FetchRemoteSources(ctx context.Context, cfg Config, httpClient *http.Client) ([]domain.WorkstationAgentSource, bool, error) {
	cfg.Normalize()
	if cfg.ServerURL == "" || cfg.WorkstationID == "" {
		return nil, false, nil
	}
	endpoint := cfg.ServerURL + "/api/v1/workstations/" + url.PathEscape(cfg.WorkstationID) + "/sources"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, false, fmt.Errorf("fetch workstation sources HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var decoded struct {
		Sources []domain.WorkstationAgentSource `json:"sources"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, false, err
	}
	return decoded.Sources, len(decoded.Sources) > 0, nil
}

// BuildPayloadWithSources scans local Agent directories according to the
// provided authoritative source list plus configured local Git repositories.
func BuildPayloadWithSources(ctx context.Context, cfg Config, activeSources, initialSources []domain.WorkstationAgentSource) (domain.WorkstationSyncPayload, []SourceSyncStat, []string) {
	cfg.Normalize()
	var warnings []string
	stats := make([]SourceSyncStat, 0, len(activeSources))

	payload := domain.WorkstationSyncPayload{
		Workstation: domain.WorkstationNode{
			ID:           cfg.WorkstationID,
			Name:         cfg.Name,
			Mode:         "remote_push",
			OS:           runtime.GOOS,
			Arch:         runtime.GOARCH,
			AgentVersion: AgentVersion,
		},
		InitialSources:  initialSources,
		OverrideSources: cfg.OverrideSources,
	}

	for _, src := range activeSources {
		maxThreads := src.MaxThreads
		if maxThreads <= 0 {
			maxThreads = cfg.MaxThreads
		}
		driver := strings.ToLower(strings.TrimSpace(src.Driver))
		dir := strings.TrimSpace(src.BaseDir)
		if dir == "" {
			if driver == "codex" {
				dir = agentsource.DefaultCodexDir()
			} else if driver == "antigravity" {
				dir = agentsource.DefaultAntigravityDir()
			}
		}

		stat := SourceSyncStat{
			Driver:        driver,
			Name:          src.Name,
			EffectiveDir:  dir,
			Enabled:       src.Enabled,
			RedactSecrets: src.RedactSecrets,
			MaxThreads:    maxThreads,
		}
		if !src.Enabled {
			stats = append(stats, stat)
			continue
		}

		switch driver {
		case "codex":
			if dir == "" {
				stats = append(stats, stat)
				continue
			}
			threads, err := codex.ScanThreads(ctx, agentsource.ScanOptions{
				BaseDir:       dir,
				MaxThreads:    maxThreads,
				RedactSecrets: src.RedactSecrets,
			})
			if err != nil {
				stat.Error = err.Error()
				warnings = append(warnings, fmt.Sprintf("codex(%s) scan: %v", src.Name, err))
			} else {
				stat.ThreadsScanned = len(threads)
				payload.Threads = append(payload.Threads, threads...)
			}
		case "antigravity":
			if dir == "" {
				stats = append(stats, stat)
				continue
			}
			threads, err := antigravity.ScanThreads(ctx, agentsource.ScanOptions{
				BaseDir:       dir,
				MaxThreads:    maxThreads,
				RedactSecrets: src.RedactSecrets,
			})
			if err != nil {
				stat.Error = err.Error()
				warnings = append(warnings, fmt.Sprintf("antigravity(%s) scan: %v", src.Name, err))
			} else {
				stat.ThreadsScanned = len(threads)
				payload.Threads = append(payload.Threads, threads...)
			}
		}
		stats = append(stats, stat)
	}

	for _, rawPath := range cfg.RepoPaths {
		p := agentsource.ExpandPath(rawPath)
		if p == "" {
			continue
		}
		snap, err := scanLocalGitRepo(ctx, p)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("git scan %s: %v", p, err))
			continue
		}
		payload.Repos = append(payload.Repos, snap)
	}

	return payload, stats, warnings
}

// BuildPayload collects local workstation metadata using local Config sources directly.
func BuildPayload(ctx context.Context, cfg Config) (domain.WorkstationSyncPayload, []string) {
	initial := BuildInitialSources(cfg)
	payload, _, warnings := BuildPayloadWithSources(ctx, cfg, initial, initial)
	return payload, warnings
}

// SyncOnceWithDetail pulls the server's latest per-workstation source config
// (unless OverrideSources is true or first connect), scans local sources, pushes
// the redacted payload, and returns detailed per-source scan metrics.
func SyncOnceWithDetail(ctx context.Context, cfg Config, httpClient *http.Client) (SyncDetail, []string, error) {
	return SyncOnceWithState(ctx, cfg, httpClient, nil)
}

// SyncOnceWithState executes a sync cycle with optional incremental thread
// deduplication state. When state is non-nil, threads whose fingerprint has not
// changed since the last successful push are skipped (while still sending a
// lightweight heartbeat/workspace payload), with periodic full reconciliation.
func SyncOnceWithState(ctx context.Context, cfg Config, httpClient *http.Client, state *SyncState) (SyncDetail, []string, error) {
	cfg.Normalize()
	if cfg.ServerURL == "" {
		return SyncDetail{}, nil, errors.New("server_url is required")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	initialSources := BuildInitialSources(cfg)
	activeSources := initialSources
	configOrigin := "cli_init"
	var preWarnings []string

	if cfg.OverrideSources {
		configOrigin = "cli_override"
	} else {
		remoteSources, hasRemote, err := FetchRemoteSources(ctx, cfg, httpClient)
		if err != nil {
			preWarnings = append(preWarnings, "拉取服务端节点配置失败，回退本地配置: "+err.Error())
		} else if hasRemote {
			if len(cfg.SelectedDrivers) > 0 {
				allow := make(map[string]bool, len(cfg.SelectedDrivers))
				for _, d := range cfg.SelectedDrivers {
					allow[strings.ToLower(strings.TrimSpace(d))] = true
				}
				filtered := make([]domain.WorkstationAgentSource, 0, len(remoteSources))
				for _, rs := range remoteSources {
					if allow[strings.ToLower(strings.TrimSpace(rs.Driver))] {
						filtered = append(filtered, rs)
					}
				}
				activeSources = filtered
			} else {
				activeSources = remoteSources
			}
			configOrigin = "server"
		}
	}

	payload, stats, scanWarnings := BuildPayloadWithSources(ctx, cfg, activeSources, initialSources)
	warnings := append(preWarnings, scanWarnings...)

	// Workspace Git repository catalog scan (server-authoritative roots with CLI/YAML initial fallback)
	effectiveRoots := cfg.WorkspaceRoots
	effectiveDepth := cfg.ScanDepth
	if effectiveDepth <= 0 {
		effectiveDepth = 5
	}
	effectiveExcludes := cfg.ExcludeNames
	if wsCfg, hasRemoteRoots, werr := FetchRemoteWorkspaceConfig(ctx, cfg, httpClient); werr == nil && hasRemoteRoots {
		effectiveRoots = wsCfg.Roots
		if wsCfg.MaxDepth > 0 {
			effectiveDepth = wsCfg.MaxDepth
		}
		if len(wsCfg.ExcludeNames) > 0 {
			effectiveExcludes = wsCfg.ExcludeNames
		}
	}
	payload.InitialScanRoots = cfg.WorkspaceRoots
	payload.InitialScanDepth = effectiveDepth
	if len(effectiveRoots) > 0 {
		payload.WorkspaceRepos = gitops.ScanWorkspace(ctx, cfg.WorkstationID, effectiveRoots, effectiveDepth, effectiveExcludes)
		payload.WorkspaceCatalogSet = true
	}

	// Incremental thread filtering across daemon ticks to avoid re-uploading
	// unchanged full transcripts over the network every cycle.
	skippedUnchanged := 0
	forceFull := state == nil || cfg.OverrideSources
	if state != nil && !forceFull {
		if state.ThreadFingerprints == nil {
			state.ThreadFingerprints = map[string]string{}
		}
		fullInterval := state.FullSyncInterval
		if fullInterval <= 0 {
			fullInterval = 30 * time.Minute
		}
		if state.LastFullSyncAt.IsZero() || time.Since(state.LastFullSyncAt) >= fullInterval {
			forceFull = true
		}
	}
	pushedFingerprints := make(map[string]string, len(payload.Threads))
	if state != nil && !forceFull {
		filtered := make([]domain.PushedAgentThread, 0, len(payload.Threads))
		for _, th := range payload.Threads {
			k := threadSyncKey(th)
			fp := threadFingerprint(th)
			if prev, ok := state.ThreadFingerprints[k]; ok && prev == fp {
				skippedUnchanged++
				continue
			}
			pushedFingerprints[k] = fp
			filtered = append(filtered, th)
		}
		payload.Threads = filtered
	} else if state != nil {
		for _, th := range payload.Threads {
			pushedFingerprints[threadSyncKey(th)] = threadFingerprint(th)
		}
	}

	// Push threads in clean batches (15 per request) so large full-transcript syncs
	// never hit HTTP payload limits or timeouts.
	const batchSize = 15
	totalThreads := len(payload.Threads)
	var aggResult domain.WorkstationSyncResult

	recordBatchSuccess := func(threads []domain.PushedAgentThread) {
		if state == nil {
			return
		}
		if state.ThreadFingerprints == nil {
			state.ThreadFingerprints = map[string]string{}
		}
		for _, th := range threads {
			k := threadSyncKey(th)
			if fp, ok := pushedFingerprints[k]; ok {
				state.ThreadFingerprints[k] = fp
			}
		}
	}

	sendBatch := func(batchPayload domain.WorkstationSyncPayload) (domain.WorkstationSyncResult, error) {
		body, err := json.Marshal(batchPayload)
		if err != nil {
			return domain.WorkstationSyncResult{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.ServerURL+"/api/v1/workstations/sync", bytes.NewReader(body))
		if err != nil {
			return domain.WorkstationSyncResult{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		if cfg.Token != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return domain.WorkstationSyncResult{}, fmt.Errorf("push sync payload: %w", err)
		}
		defer resp.Body.Close()

		respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return domain.WorkstationSyncResult{}, fmt.Errorf("read sync response: %w", err)
		}
		if resp.StatusCode >= 300 {
			return domain.WorkstationSyncResult{}, fmt.Errorf("server returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
		}
		var result domain.WorkstationSyncResult
		if err := json.Unmarshal(respBytes, &result); err != nil {
			return domain.WorkstationSyncResult{}, fmt.Errorf("decode sync response: %w", err)
		}
		return result, nil
	}

	if totalThreads <= batchSize {
		r, err := sendBatch(payload)
		if err != nil {
			return SyncDetail{}, warnings, err
		}
		recordBatchSuccess(payload.Threads)
		aggResult = r
	} else {
		for start := 0; start < totalThreads; start += batchSize {
			end := start + batchSize
			if end > totalThreads {
				end = totalThreads
			}
			bp := domain.WorkstationSyncPayload{
				Workstation: payload.Workstation,
				Threads:     payload.Threads[start:end],
			}
			if start == 0 {
				bp.InitialSources = payload.InitialSources
				bp.OverrideSources = payload.OverrideSources
				bp.Repos = payload.Repos
				bp.WorkspaceRepos = payload.WorkspaceRepos
				bp.WorkspaceCatalogSet = payload.WorkspaceCatalogSet
				bp.InitialScanRoots = payload.InitialScanRoots
				bp.InitialScanDepth = payload.InitialScanDepth
			}
			r, err := sendBatch(bp)
			if err != nil {
				return SyncDetail{}, warnings, err
			}
			recordBatchSuccess(bp.Threads)
			aggResult.Workstation = r.Workstation
			aggResult.EffectiveSources = r.EffectiveSources
			aggResult.EffectiveWorkspaceRoots = r.EffectiveWorkspaceRoots
			aggResult.EffectiveScanDepth = r.EffectiveScanDepth
			aggResult.EffectiveExcludeNames = r.EffectiveExcludeNames
			aggResult.SyncedAt = r.SyncedAt
			aggResult.ThreadsSynced += r.ThreadsSynced
			aggResult.EvidenceSynced += r.EvidenceSynced
			aggResult.ReposProcessed += r.ReposProcessed
			aggResult.WorkspaceReposSynced += r.WorkspaceReposSynced
			aggResult.CommitsSynced += r.CommitsSynced
			aggResult.CommitsReconciled += r.CommitsReconciled
			aggResult.PendingBranchJobs = r.PendingBranchJobs
			aggResult.Warnings = append(aggResult.Warnings, r.Warnings...)
		}
	}

	if state != nil && forceFull {
		state.LastFullSyncAt = time.Now()
	}

	return SyncDetail{
		Result:                  aggResult,
		ConfigOrigin:            configOrigin,
		SourceStats:             stats,
		ThreadsSkippedUnchanged: skippedUnchanged,
	}, warnings, nil
}

// SyncOnce executes a single sync cycle and returns the server sync summary.
func SyncOnce(ctx context.Context, cfg Config, httpClient *http.Client) (domain.WorkstationSyncResult, []string, error) {
	detail, warnings, err := SyncOnceWithDetail(ctx, cfg, httpClient)
	return detail.Result, warnings, err
}

func scanLocalGitRepo(ctx context.Context, repoPath string) (domain.PushedGitRepo, error) {
	abs, err := filepath.Abs(repoPath)
	if err != nil {
		return domain.PushedGitRepo{}, err
	}
	branch, err := runGit(ctx, abs, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return domain.PushedGitRepo{}, err
	}
	remoteURL, _ := runGit(ctx, abs, "config", "--get", "remote.origin.url")
	logOut, err := runGit(ctx, abs, "log", "-n", "15", "--pretty=format:%H%x1f%s%x1f%an%x1f%ae%x1f%aI")
	if err != nil {
		return domain.PushedGitRepo{}, err
	}

	var commits []domain.PushedGitCommit
	for _, line := range strings.Split(logOut, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\x1f")
		if len(parts) < 5 {
			continue
		}
		sha := strings.TrimSpace(parts[0])
		commits = append(commits, domain.PushedGitCommit{
			SHA:         sha,
			Title:       strings.TrimSpace(parts[1]),
			Author:      strings.TrimSpace(parts[2]),
			AuthorEmail: strings.TrimSpace(parts[3]),
			CommittedAt: strings.TrimSpace(parts[4]),
			PatchID:     computePatchID(ctx, abs, sha),
		})
	}

	return domain.PushedGitRepo{
		RepoName:   filepath.Base(abs),
		RepoPath:   abs,
		BranchName: strings.TrimSpace(branch),
		RemoteURL:  agentsource.Redact(strings.TrimSpace(remoteURL)),
		Commits:    commits,
	}, nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func computePatchID(ctx context.Context, dir, sha string) string {
	showCmd := exec.CommandContext(ctx, "git", "-C", dir, "show", "--format=", "--no-color", sha)
	patchCmd := exec.CommandContext(ctx, "git", "patch-id", "--stable")
	diffBytes, err := showCmd.Output()
	if err != nil || len(diffBytes) == 0 {
		return ""
	}
	patchCmd.Stdin = bytes.NewReader(diffBytes)
	out, err := patchCmd.Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	if len(fields) > 0 {
		return fields[0]
	}
	return ""
}
