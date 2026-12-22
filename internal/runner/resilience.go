// resilience.go 实现执行异常分类、故障切换（Failover）判定与指数退避重试策略。
// 将底层 CLI 报错与日志映射为确定性的错误类别，供调度器自动决定：
// 切换备用 Runner（配额/凭据失效）或原地退避重试（网络抖动/静默卡死/进程中断）。
package runner

import (
	"errors"
	"strings"
	"time"
)

// 确定性执行失败类别常量，用于调度容错策略分流与前端状态徽章展示。
const (
	FailureQuotaExhausted    = "quota_exhausted"    // 上游模型配额耗尽或 429 限流
	FailureAuthExpired       = "auth_expired"       // OAuth/API Key 凭据过期或未登录
	FailureInactivityTimeout = "inactivity_timeout" // 静默看门狗判定子进程卡死超时
	FailureStepTimeout       = "step_timeout"       // 单步或总执行预算超时
	FailureNetworkError      = "network_error"      // 网络断连、上游 5xx 或网关超时
	FailureInterrupted       = "interrupted"        // 服务端重启或外部信号中断，可断点恢复
	FailureExecutionError    = "execution_error"    // 其余业务/命令类一般执行失败
)

// 哨兵错误：分别标识静默看门狗触发终止，以及用户主动下发 Steer 介入指令。
var (
	ErrInactivityTimeout = errors.New("inactivity_timeout")
	ErrSteerRequested    = errors.New("steer_requested")
)

// ClassifyExecutionError 根据原始报错信息与捕获输出做确定性故障分类，
// 供自动切换备用 Runner、瞬态重试与前端诊断展示使用。
func ClassifyExecutionError(errMsg, output string) string {
	combined := strings.ToLower(strings.TrimSpace(errMsg + "\n" + output))
	if combined == "" {
		return ""
	}
	if strings.Contains(combined, "inactivity_timeout") || strings.Contains(combined, "静默超时") {
		return FailureInactivityTimeout
	}
	for _, tok := range []string{
		"resource_exhausted", "code 429", "http 429", "status 429", "too many requests",
		"quota reached", "quota exceeded", "usage limit", "rate limit", "rate_limit",
		"insufficient_quota", "credits exhausted", "billing hard limit",
	} {
		if strings.Contains(combined, tok) {
			return FailureQuotaExhausted
		}
	}
	for _, tok := range []string{
		"refresh token", "access token could not be refreshed", "invalid_grant",
		"token expired", "unauthorized", "http 401", "status 401", "not logged in",
		"authentication failed", "invalid api key", "invalid_api_key", "login required",
	} {
		if strings.Contains(combined, tok) {
			return FailureAuthExpired
		}
	}
	if strings.Contains(combined, "执行超时") || strings.Contains(combined, "deadline exceeded") {
		return FailureStepTimeout
	}
	for _, tok := range []string{
		"connection reset by peer", "connection refused", "tls handshake timeout",
		"i/o timeout", "temporary failure in name resolution", "no such host",
		"unexpected eof", "broken pipe", "bad gateway", "service unavailable",
		"gateway timeout", "http 502", "http 503", "http 504",
		"status 502", "status 503", "status 504", "code 502", "code 503", "code 504",
		"502 bad gateway", "503 service unavailable", "504 gateway timeout",
		"overloaded", "overloaded_error", "server_error", "internal server error",
		"econnreset", "etimedout", "socket hang up", "stream disconnected",
		"connection closed", "try again later", "temporarily unavailable",
		"upstream request timeout", "dial tcp", "error sending request",
		"workspace routing discovery failed",
	} {
		if strings.Contains(combined, tok) {
			return FailureNetworkError
		}
	}
	if strings.Contains(combined, "服务端重启中断") || strings.Contains(combined, "interrupted") {
		return FailureInterrupted
	}
	return FailureExecutionError
}

// ShouldFailoverRunner 判断该失败类别是否应触发 Runner 级故障切换（仅限配额耗尽或凭据失效）。
func ShouldFailoverRunner(category string) bool {
	return category == FailureQuotaExhausted || category == FailureAuthExpired
}

// ShouldAutoRetry 判断该失败类别是否属于可原地自动重试的瞬态/可恢复异常。
func ShouldAutoRetry(category string) bool {
	switch category {
	case FailureInactivityTimeout, FailureNetworkError, FailureStepTimeout, FailureInterrupted:
		return true
	default:
		return false
	}
}

// RetryBackoffDuration 返回受上限约束的指数退避等待时长，防止瞬态网络或上游波动触发风暴重试。
func RetryBackoffDuration(category string, attemptCount int) time.Duration {
	if attemptCount < 1 {
		attemptCount = 1
	}
	if category == FailureNetworkError {
		switch attemptCount {
		case 1:
			return 5 * time.Second
		case 2:
			return 15 * time.Second
		default:
			return 30 * time.Second
		}
	}
	switch attemptCount {
	case 1:
		return 3 * time.Second
	case 2:
		return 10 * time.Second
	default:
		return 20 * time.Second
	}
}

// FailureCategoryLabel 返回失败类别对应的简明中文展示标签。
func FailureCategoryLabel(cat string) string {
	switch strings.TrimSpace(cat) {
	case FailureQuotaExhausted:
		return "配额/限流耗尽"
	case FailureAuthExpired:
		return "凭证/登录失效"
	case FailureInactivityTimeout:
		return "静默卡死超时"
	case FailureStepTimeout:
		return "步骤执行超时"
	case FailureNetworkError:
		return "网络/上游异常"
	case FailureInterrupted:
		return "进程中断可恢复"
	case FailureExecutionError:
		return "执行异常"
	default:
		return ""
	}
}
