//go:build !unix

// proc_other.go 为非 Unix 平台（如 Windows）提供进程组管理与 CPU 采样的降级实现。
// 非 Unix 环境下直接终止主子进程，且不提供 Process Group 级 CPU 活跃度采样。
package runner

import (
	"os/exec"
	"time"
)

// configureProcessGroup 在非 Unix 平台为空操作。
func configureProcessGroup(cmd *exec.Cmd) {}

// terminateProcessGroup 在非 Unix 平台直接调用 Process.Kill 终止子进程，并最多等待 grace 回收退出信号。
func terminateProcessGroup(cmd *exec.Cmd, done <-chan error, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	if done != nil {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}
}

// processGroupCPUMillis 在非 Unix 平台固定返回 (0, false)，静默看门狗将按固定阈值判定超时。
func processGroupCPUMillis(pgid int) (int64, bool) {
	return 0, false
}
