package agentsource

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// DriverSpec describes a pluggable L2 AgentSource driver implementation.
type DriverSpec struct {
	Driver      string
	DisplayName string
	Scan        func(ctx context.Context, opts ScanOptions) ([]domain.PushedAgentThread, error)
	IsNoise     func(pt domain.PushedAgentThread) bool
}

var (
	driversMu sync.RWMutex
	drivers   = map[string]DriverSpec{}
	order     []string
)

// RegisterDriver registers a built-in or external L2 AgentSource driver.
func RegisterDriver(spec DriverSpec) {
	key := strings.ToLower(strings.TrimSpace(spec.Driver))
	if key == "" {
		return
	}
	spec.Driver = key
	if strings.TrimSpace(spec.DisplayName) == "" {
		spec.DisplayName = key
	}
	driversMu.Lock()
	defer driversMu.Unlock()
	if _, exists := drivers[key]; !exists {
		order = append(order, key)
	}
	drivers[key] = spec
}

// LookupDriver resolves a registered AgentSource driver by canonical key.
func LookupDriver(driver string) (DriverSpec, bool) {
	key := strings.ToLower(strings.TrimSpace(driver))
	driversMu.RLock()
	defer driversMu.RUnlock()
	spec, ok := drivers[key]
	return spec, ok
}

// SupportedDrivers returns all registered AgentSource driver keys in stable order.
func SupportedDrivers() []string {
	driversMu.RLock()
	defer driversMu.RUnlock()
	out := make([]string, len(order))
	copy(out, order)
	if len(out) == 0 {
		return nil
	}
	return out
}

// DefaultWorkstationSources builds initial enabled WorkstationAgentSource rows
// for all registered L2 AgentSource drivers.
func DefaultWorkstationSources(wsID string) []domain.WorkstationAgentSource {
	driversMu.RLock()
	defer driversMu.RUnlock()
	keys := make([]string, len(order))
	copy(keys, order)
	sort.Strings(keys)
	out := make([]domain.WorkstationAgentSource, 0, len(keys))
	for _, k := range keys {
		spec := drivers[k]
		out = append(out, domain.WorkstationAgentSource{
			WorkstationID: wsID,
			Driver:        spec.Driver,
			Name:          spec.DisplayName,
			BaseDir:       "",
			Enabled:       true,
			RedactSecrets: false,
			MaxThreads:    60,
		})
	}
	return out
}

// ScanByDriver dispatches thread scanning to the registered L2 AgentSource driver.
func ScanByDriver(ctx context.Context, driver string, opts ScanOptions) ([]domain.PushedAgentThread, error) {
	spec, ok := LookupDriver(driver)
	if !ok || spec.Scan == nil {
		return nil, fmt.Errorf("unsupported agent source driver %q", driver)
	}
	return spec.Scan(ctx, opts)
}

// IsNoiseThread delegates noise/subagent thread detection to the registered L2 driver.
func IsNoiseThread(driver string, pt domain.PushedAgentThread) bool {
	spec, ok := LookupDriver(driver)
	if !ok || spec.IsNoise == nil {
		return false
	}
	return spec.IsNoise(pt)
}
