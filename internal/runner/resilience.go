package runner

import (
	"errors"
	"strings"
	"time"
)

const (
	FailureQuotaExhausted    = "quota_exhausted"
	FailureAuthExpired       = "auth_expired"
	FailureInactivityTimeout = "inactivity_timeout"
	FailureStepTimeout       = "step_timeout"
	FailureNetworkError      = "network_error"
	FailureInterrupted       = "interrupted"
	FailureExecutionError    = "execution_error"
)

var (
	ErrInactivityTimeout = errors.New("inactivity_timeout")
	ErrSteerRequested    = errors.New("steer_requested")
)

// ClassifyExecutionError maps raw CLI errors and captured output into a
// deterministic failure category used for auto-failover, retry, and UI badges.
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

func ShouldFailoverRunner(category string) bool {
	return category == FailureQuotaExhausted || category == FailureAuthExpired
}

func ShouldAutoRetry(category string) bool {
	switch category {
	case FailureInactivityTimeout, FailureNetworkError, FailureStepTimeout, FailureInterrupted:
		return true
	default:
		return false
	}
}

// RetryBackoffDuration returns a bounded exponential backoff delay before
// automatically retrying a transient execution failure.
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
