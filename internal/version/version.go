// Package version 提供编译期通过 `-ldflags -X` 注入的版本号、提交哈希与构建时间元数据。
package version

import (
	"fmt"
	"runtime"
)

// 构建期元信息变量，默认值为开发态占位符，发布构建时由 ldflags 覆盖。
var (
	Version   = "dev"
	Commit    = "none"
	BuildTime = "unknown"
)

// String 格式化输出供各二进制 `--version` 参数展示的完整版本与平台信息。
func String(binaryName string) string {
	return fmt.Sprintf(
		"%s %s (commit=%s, built=%s, %s/%s)",
		binaryName,
		Version,
		Commit,
		BuildTime,
		runtime.GOOS,
		runtime.GOARCH,
	)
}
