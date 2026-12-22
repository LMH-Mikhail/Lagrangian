//go:build !darwin

// open_other.go 为 Linux 与 Windows 平台提供默认凭据后端入口，统一路由至 AES-256-GCM 加密文件库。
package secrets

// Open 在 Linux 与 Windows 上打开 AES-256-GCM 加密文件凭据库。
// 无头服务器或容器可通过 systemd EnvironmentFile / 容器密钥注入 LAGRANGIAN_MASTER_KEY，无需桌面 Keyring。
func Open(fallbackDir string) (Store, error) {
	return NewFileStore(fallbackDir)
}
