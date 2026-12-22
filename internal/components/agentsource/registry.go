// 文件职责：实现 L2 AgentSource 驱动注册表与统一调度入口。
// 各本地编码 Agent 适配器（如 codex、antigravity）在 init() 中自注册扫描函数与噪声会话判定钩子，
// 使工作节点采集器与服务端同步逻辑无需硬编码具体 Agent 类型即可动态发现与过滤会话。
package agentsource

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/lagrangian-dev/lagrangian/internal/domain"
)

// DriverSpec 描述一个可插拔 L2 AgentSource 驱动的元信息、本地扫描入口与噪声会话过滤器。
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

// RegisterDriver 注册内置或扩展的 L2 AgentSource 驱动，并按首次注册顺序维护稳定遍历序列。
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

// LookupDriver 按规范化（小写去空白）驱动键查找已注册的 AgentSource 驱动定义。
func LookupDriver(driver string) (DriverSpec, bool) {
	key := strings.ToLower(strings.TrimSpace(driver))
	driversMu.RLock()
	defer driversMu.RUnlock()
	spec, ok := drivers[key]
	return spec, ok
}

// SupportedDrivers 按注册顺序返回全部已注册的 AgentSource 驱动键列表。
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

// DefaultWorkstationSources 为新接入的工作节点生成所有已注册 AgentSource 驱动的默认采集配置。
// 默认 BaseDir 留空（由各驱动自动探测环境变量或用户主目录），MaxThreads 默认 60。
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

// ScanByDriver 将指定驱动的本地会话扫描请求路由到对应的 L2 AgentSource 实现。
func ScanByDriver(ctx context.Context, driver string, opts ScanOptions) ([]domain.PushedAgentThread, error) {
	spec, ok := LookupDriver(driver)
	if !ok || spec.Scan == nil {
		return nil, fmt.Errorf("unsupported agent source driver %q", driver)
	}
	return spec.Scan(ctx, opts)
}

// IsNoiseThread 委托对应 L2 驱动判断上报会话是否属于无显式用户诉求的内部子 Agent/噪声会话，
// 用于服务端入库前防御旧版本工作节点推入冗余记录。
func IsNoiseThread(driver string, pt domain.PushedAgentThread) bool {
	spec, ok := LookupDriver(driver)
	if !ok || spec.IsNoise == nil {
		return false
	}
	return spec.IsNoise(pt)
}
