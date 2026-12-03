package version

import (
	"runtime"
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	origVersion, origCommit, origBuildTime := Version, Commit, BuildTime
	t.Cleanup(func() {
		Version, Commit, BuildTime = origVersion, origCommit, origBuildTime
	})

	Version = "v1.0.1"
	Commit = "abc1234"
	BuildTime = "2026-12-03T07:00:00Z"

	got := String("lagrangian-server")
	wantParts := []string{
		"lagrangian-server v1.0.1",
		"commit=abc1234",
		"built=2026-12-03T07:00:00Z",
		runtime.GOOS + "/" + runtime.GOARCH,
	}
	for _, part := range wantParts {
		if !strings.Contains(got, part) {
			t.Fatalf("String() = %q, want substring %q", got, part)
		}
	}
}
