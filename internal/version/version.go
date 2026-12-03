package version

import (
	"fmt"
	"runtime"
)

// Build-time metadata injected via -ldflags -X.
var (
	Version   = "dev"
	Commit    = "none"
	BuildTime = "unknown"
)

// String formats build metadata for CLI --version output.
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
