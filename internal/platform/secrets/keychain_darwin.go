//go:build darwin

// keychain_darwin.go 实现 macOS 平台零 CGO 的 Keychain 凭据存储后端及平台存储自动路由。
// 通过调用系统内置 `security` CLI 存取通用密码项，同时在无头守护进程（SSH/launchd）
// 或已有本地加密库（vault.json）场景下平滑回退到 AES-256-GCM 加密文件存储。
package secrets

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const keychainService = "Lagrangian"

// KeychainStore 通过系统 `security` CLI 访问 macOS Keychain，保持纯 Go 零 CGO 部署约束。
type KeychainStore struct {
	service string
}

// Open 按优先级选择 macOS 凭据存储后端：
// 1. 若环境变量 LAGRANGIAN_SECRET_BACKEND=file，强制使用 AES-256-GCM 加密文件库（适合无头 SSH/launchd）；
// 2. 若未显式指定 keychain 且 fallbackDir 中已存在 vault.json，自动沿用加密文件库以保证重启或 CLI 命令访问一致；
// 3. 否则若存在系统 `security` 命令则使用 macOS Keychain，缺失时回退加密文件库。
func Open(fallbackDir string) (Store, error) {
	backend := strings.ToLower(strings.TrimSpace(os.Getenv("LAGRANGIAN_SECRET_BACKEND")))
	if backend == "file" {
		return NewFileStore(fallbackDir)
	}
	if backend != "keychain" && fallbackDir != "" {
		if _, err := os.Stat(filepath.Join(fallbackDir, "vault.json")); err == nil {
			return NewFileStore(fallbackDir)
		}
	}
	if _, err := exec.LookPath("security"); err != nil {
		return NewFileStore(fallbackDir)
	}
	return &KeychainStore{service: keychainService}, nil
}

// BackendName 返回当前后端标识 "macos_keychain"。
func (k *KeychainStore) BackendName() string {
	return "macos_keychain"
}

// Get 从 macOS Keychain 读取指定 ref 对应的凭据，未找到时统一映射为 ErrNotFound。
func (k *KeychainStore) Get(ref string) (string, error) {
	cmd := exec.Command("security", "find-generic-password", "-s", k.service, "-a", ref, "-w")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if strings.Contains(stderr.String(), "could not be found") {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("keychain get %q: %s", ref, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}

// Set 将凭据写入或覆盖（-U）到 macOS Keychain 的 Lagrangian 服务条目中。
func (k *KeychainStore) Set(ref string, value string) error {
	if ref == "" {
		return errors.New("secret ref must not be empty")
	}
	cmd := exec.Command("security", "add-generic-password", "-U", "-s", k.service, "-a", ref, "-w", value)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("keychain set %q: %s", ref, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Delete 从 macOS Keychain 幂等删除指定 ref 的凭据条目（不存在不报错）。
func (k *KeychainStore) Delete(ref string) error {
	cmd := exec.Command("security", "delete-generic-password", "-s", k.service, "-a", ref)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if strings.Contains(stderr.String(), "could not be found") {
			return nil
		}
		return fmt.Errorf("keychain delete %q: %s", ref, strings.TrimSpace(stderr.String()))
	}
	return nil
}
