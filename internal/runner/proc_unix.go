//go:build unix

package runner

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// terminateProcessGroup gracefully sends SIGTERM to the entire child process
// group, waits up to grace for done to close, and falls back to SIGKILL so no
// orphaned SSH/Node/Docker children survive timeouts, cancellations, or steers.
func terminateProcessGroup(cmd *exec.Cmd, done <-chan error, grace time.Duration) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	pgid := cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	if grace <= 0 {
		grace = 3 * time.Second
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

// processGroupCPUMillis sums the cumulative CPU time (in milliseconds) of all
// live processes belonging to process group pgid. Used by the inactivity
// watchdog to distinguish genuinely active long-streaming processes (such as a
// CLI receiving a multi-minute non-delta LLM response) from truly hung/idle
// processes.
func processGroupCPUMillis(pgid int) (int64, bool) {
	if pgid <= 0 {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-ax", "-o", "pgid=,time=").Output()
	if err != nil {
		return 0, false
	}
	return parseProcessGroupCPUMillis(string(out), pgid)
}

func parseProcessGroupCPUMillis(psOutput string, targetPGID int) (int64, bool) {
	var total int64
	found := false
	for _, line := range strings.Split(psOutput, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pgid, err := strconv.Atoi(fields[0])
		if err != nil || pgid != targetPGID {
			continue
		}
		ms, ok := parsePSCPUTimeMillis(fields[1])
		if !ok {
			continue
		}
		total += ms
		found = true
	}
	return total, found
}

// parsePSCPUTimeMillis parses POSIX/BSD ps TIME formats:
// "MM:SS.cc", "MM:SS", "HH:MM:SS", "HH:MM:SS.cc", or "D-HH:MM:SS".
func parsePSCPUTimeMillis(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	var days int64
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		d, err := strconv.ParseInt(s[:idx], 10, 64)
		if err != nil || d < 0 {
			return 0, false
		}
		days = d
		s = s[idx+1:]
	}
	var fracMillis int64
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		frac := s[dot+1:]
		s = s[:dot]
		if len(frac) > 3 {
			frac = frac[:3]
		}
		for len(frac) < 3 {
			frac += "0"
		}
		f, err := strconv.ParseInt(frac, 10, 64)
		if err != nil || f < 0 {
			return 0, false
		}
		fracMillis = f
	}
	parts := strings.Split(s, ":")
	var hours, mins, secs int64
	switch len(parts) {
	case 2:
		m, err1 := strconv.ParseInt(parts[0], 10, 64)
		sec, err2 := strconv.ParseInt(parts[1], 10, 64)
		if err1 != nil || err2 != nil {
			return 0, false
		}
		mins, secs = m, sec
	case 3:
		h, err1 := strconv.ParseInt(parts[0], 10, 64)
		m, err2 := strconv.ParseInt(parts[1], 10, 64)
		sec, err3 := strconv.ParseInt(parts[2], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			return 0, false
		}
		hours, mins, secs = h, m, sec
	default:
		return 0, false
	}
	totalSec := days*86400 + hours*3600 + mins*60 + secs
	return totalSec*1000 + fracMillis, true
}
