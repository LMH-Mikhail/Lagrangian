package core

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/lagrangian-dev/lagrangian/internal/config"
	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// OrbitSectorNodeLayout describes a single node's computed ring assignment under
// strict hard-capacity orbit layout rules (matching frontend/src/utils/orbitLayout.ts).
type OrbitSectorNodeLayout struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Subtitle string `json:"subtitle,omitempty"`
	Status   string `json:"status,omitempty"`
	JoinedAt string `json:"joined_at,omitempty"`
	Ring     int    `json:"ring"`   // 1..ring_count = on-orbit ring; 0 = overflow (未上轨)
	Manual   bool   `json:"manual"` // true when explicitly pinned via node_rings
}

// OrbitSectorLayout represents the complete computed ring distribution for one orbit sector.
type OrbitSectorLayout struct {
	Sector         string                          `json:"sector"`
	RingCount      int                             `json:"ring_count"`
	RingCapacities []int                           `json:"ring_capacities"`
	TotalCapacity  int                             `json:"total_capacity"`
	SortOrder      string                          `json:"sort_order"`
	TotalNodes     int                             `json:"total_nodes"`
	OnOrbitCount   int                             `json:"on_orbit_count"`
	OverflowCount  int                             `json:"overflow_count"`
	Rings          map[int][]OrbitSectorNodeLayout `json:"rings"`
	Overflow       []OrbitSectorNodeLayout         `json:"overflow,omitempty"`
}

func parseOrbitJoinTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func pickProductLineJoinedAtBackend(nodes []domain.OrbitNode, sortOrder string) string {
	var bestT time.Time
	var bestRaw string
	for _, n := range nodes {
		raw := strings.TrimSpace(n.Meta["joined_at"])
		t := parseOrbitJoinTime(raw)
		if t.IsZero() {
			continue
		}
		if bestT.IsZero() || (sortOrder == "oldest_first" && t.Before(bestT)) || (sortOrder != "oldest_first" && t.After(bestT)) {
			bestT = t
			bestRaw = raw
		}
	}
	return bestRaw
}

func extractSectorLayoutItems(snap domain.OrbitSnapshot, sector, sortOrder string) []OrbitSectorNodeLayout {
	switch sector {
	case "tasks":
		var out []OrbitSectorNodeLayout
		for _, n := range snap.Nodes {
			if n.Ring != 1 {
				continue
			}
			sub := n.Meta["product_line"]
			if sub == "" {
				sub = n.Subtitle
			}
			out = append(out, OrbitSectorNodeLayout{
				ID:       n.ID,
				Label:    n.Label,
				Subtitle: sub,
				Status:   n.Status,
				JoinedAt: n.Meta["joined_at"],
			})
		}
		return out
	case "issues":
		var out []OrbitSectorNodeLayout
		for _, n := range snap.Nodes {
			if n.Ring != 2 {
				continue
			}
			sub := n.Subtitle
			if sub == "" {
				sub = n.Status
			}
			out = append(out, OrbitSectorNodeLayout{
				ID:       n.ID,
				Label:    n.Label,
				Subtitle: sub,
				Status:   n.Status,
				JoinedAt: n.Meta["joined_at"],
			})
		}
		return out
	case "repos":
		var out []OrbitSectorNodeLayout
		for _, n := range snap.Nodes {
			if n.Ring != 3 {
				continue
			}
			sub := n.Meta["default_branch"]
			if sub == "" {
				sub = n.Subtitle
			}
			if sub == "" {
				sub = "main"
			}
			out = append(out, OrbitSectorNodeLayout{
				ID:       n.ID,
				Label:    n.Label,
				Subtitle: sub,
				Status:   n.Status,
				JoinedAt: n.Meta["joined_at"],
			})
		}
		return out
	case "components":
		var out []OrbitSectorNodeLayout
		for _, n := range snap.Nodes {
			if n.Ring != 4 {
				continue
			}
			out = append(out, OrbitSectorNodeLayout{
				ID:       n.ID,
				Label:    n.Label,
				Subtitle: n.Status,
				Status:   n.Status,
				JoinedAt: n.Meta["joined_at"],
			})
		}
		return out
	case "products":
		byName := map[string][]domain.OrbitNode{}
		add := func(raw string, n domain.OrbitNode) {
			name := strings.TrimSpace(raw)
			if name == "" {
				name = "未分组"
			}
			byName[name] = append(byName[name], n)
		}
		for _, n := range snap.Nodes {
			if n.Ring == 1 {
				add(n.Meta["product_line"], n)
			}
		}
		for _, n := range snap.Nodes {
			if n.Ring == 2 || n.Ring == 3 {
				for _, pl := range strings.Split(n.Meta["product_lines"], ",") {
					pl = strings.TrimSpace(pl)
					if pl != "" {
						if _, ok := byName[pl]; ok {
							add(pl, n)
						}
					}
				}
			}
		}
		names := make([]string, 0, len(byName))
		for name := range byName {
			names = append(names, name)
		}
		sort.Strings(names)
		out := make([]OrbitSectorNodeLayout, 0, len(names))
		for _, name := range names {
			grp := byName[name]
			out = append(out, OrbitSectorNodeLayout{
				ID:       "pl:" + name,
				Label:    name,
				JoinedAt: pickProductLineJoinedAtBackend(grp, sortOrder),
			})
		}
		return out
	default:
		return nil
	}
}

// ComputeOrbitSectorLayout computes strict hard-capacity ring placement for a
// single orbit sector, matching frontend/src/utils/orbitLayout.ts 1-to-1.
func ComputeOrbitSectorLayout(snap domain.OrbitSnapshot, orbitCfg config.OrbitConfig, sector string) OrbitSectorLayout {
	sc, ok := orbitCfg.Sectors[sector]
	if !ok {
		sc = config.DefaultOrbitSectorConfig()
	}
	ringCount := sc.RingCount
	if ringCount < 1 {
		ringCount = 2
	}
	if ringCount > 5 {
		ringCount = 5
	}
	caps := make([]int, ringCount)
	totalCap := 0
	defaults := []int{4, 8, 12, 16, 20}
	for i := 0; i < ringCount; i++ {
		if i < len(sc.RingCapacities) && sc.RingCapacities[i] >= 1 {
			caps[i] = sc.RingCapacities[i]
		} else {
			caps[i] = defaults[i]
		}
		totalCap += caps[i]
	}
	sortOrder := "newest_first"
	if sc.SortOrder == "oldest_first" {
		sortOrder = "oldest_first"
	}

	items := extractSectorLayoutItems(snap, sector, sortOrder)

	lessByTime := func(a, b OrbitSectorNodeLayout) bool {
		ta := parseOrbitJoinTime(a.JoinedAt)
		tb := parseOrbitJoinTime(b.JoinedAt)
		if !ta.Equal(tb) {
			if ta.IsZero() {
				return false
			}
			if tb.IsZero() {
				return true
			}
			if sortOrder == "oldest_first" {
				return ta.Before(tb)
			}
			return ta.After(tb)
		}
		return a.Label < b.Label
	}

	type pinnedCand struct {
		item       OrbitSectorNodeLayout
		targetRing int
	}
	var pinned []pinnedCand
	var unpinned []OrbitSectorNodeLayout

	for _, it := range items {
		if r := sc.NodeRings[it.ID]; r >= 1 {
			if r > ringCount {
				r = ringCount
			}
			pinned = append(pinned, pinnedCand{item: it, targetRing: r})
		} else {
			unpinned = append(unpinned, it)
		}
	}

	sort.SliceStable(pinned, func(i, j int) bool {
		return lessByTime(pinned[i].item, pinned[j].item)
	})

	rings := make(map[int][]OrbitSectorNodeLayout, ringCount)
	for r := 1; r <= ringCount; r++ {
		rings[r] = []OrbitSectorNodeLayout{}
	}
	usedCount := make([]int, ringCount+1)

	for _, pc := range pinned {
		if usedCount[pc.targetRing] < caps[pc.targetRing-1] {
			it := pc.item
			it.Ring = pc.targetRing
			it.Manual = true
			rings[pc.targetRing] = append(rings[pc.targetRing], it)
			usedCount[pc.targetRing]++
		} else {
			unpinned = append(unpinned, pc.item)
		}
	}

	sort.SliceStable(unpinned, func(i, j int) bool {
		return lessByTime(unpinned[i], unpinned[j])
	})

	var overflow []OrbitSectorNodeLayout
	curRing := 1
	for _, it := range unpinned {
		for curRing <= ringCount && usedCount[curRing] >= caps[curRing-1] {
			curRing++
		}
		if curRing <= ringCount {
			it.Ring = curRing
			it.Manual = false
			rings[curRing] = append(rings[curRing], it)
			usedCount[curRing]++
		} else {
			it.Ring = 0
			it.Manual = false
			overflow = append(overflow, it)
		}
	}

	onOrbit := len(items) - len(overflow)
	return OrbitSectorLayout{
		Sector:         sector,
		RingCount:      ringCount,
		RingCapacities: caps,
		TotalCapacity:  totalCap,
		SortOrder:      sortOrder,
		TotalNodes:     len(items),
		OnOrbitCount:   onOrbit,
		OverflowCount:  len(overflow),
		Rings:          rings,
		Overflow:       overflow,
	}
}

// OrbitSectorLayouts computes strict hard-cap orbit layouts for the requested
// sector ("tasks"|"products"|"components"|"repos"|"issues") or all 5 sectors when empty/"all".
func (s *Service) OrbitSectorLayouts(ctx context.Context, sector string) (domain.OrbitSnapshot, map[string]OrbitSectorLayout, error) {
	snap, err := s.OrbitSnapshot(ctx)
	if err != nil {
		return domain.OrbitSnapshot{}, nil, err
	}
	orbitCfg := s.Config().Orbit
	target := strings.ToLower(strings.TrimSpace(sector))
	var sectors []string
	if target == "" || target == "all" {
		sectors = config.OrbitSectorKeys
	} else {
		valid := false
		for _, k := range config.OrbitSectorKeys {
			if k == target {
				valid = true
				break
			}
		}
		if valid {
			sectors = []string{target}
		} else {
			sectors = config.OrbitSectorKeys
		}
	}
	out := make(map[string]OrbitSectorLayout, len(sectors))
	for _, k := range sectors {
		out[k] = ComputeOrbitSectorLayout(snap, orbitCfg, k)
	}
	return snap, out, nil
}
