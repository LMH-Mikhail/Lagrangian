// Package secrets 定义跨平台加密凭据存储契约，确保所有 API Token、密码与机器人密钥
// 严格遵循零明文存储红线——绝不落盘至 config.yaml、SQLite 或运行日志中。
package secrets

import "errors"

// ErrNotFound 在请求的凭据引用键（SecretRef）不存在时返回。
var ErrNotFound = errors.New("secret not found")

// Store 定义 Linux、macOS 与 Windows 共享的最小加密凭据存取接口。
type Store interface {
	BackendName() string
	Get(ref string) (string, error)
	Set(ref string, value string) error
	Delete(ref string) error
}
