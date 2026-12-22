// file_store.go 实现基于 AES-256-GCM 的本地加密凭据文件存储（零明文落盘）。
// 安全设计：
// 1. 凭据目录权限 0700，主密钥文件（.master.key）与密文库（vault.json）均为 0600 仅当前用户可读；
// 2. 支持通过环境变量 LAGRANGIAN_MASTER_KEY 注入外部主密钥（经 SHA-256 派生为 32 字节 AES-256 密钥），适配无头容器与 systemd；
// 3. 每次加密生成独立随机 Nonce 并通过临时文件 + 原子重命名写回，防重放且防写入中断损坏。
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// FileStore 使用 AES-256-GCM 将敏感凭据加密保存在用户私有文件中。
// 它是无头 Linux 服务器/容器的一等凭据后端，同时可作为 macOS/Windows 的回退或测试后端。
type FileStore struct {
	mu      sync.Mutex
	dir     string
	vault   string
	keyFile string
}

// NewFileStore 在 dir 下初始化权限为 0700 的 AES-256-GCM 加密凭据库实例。
func NewFileStore(dir string) (*FileStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create secrets dir: %w", err)
	}
	return &FileStore{
		dir:     dir,
		vault:   filepath.Join(dir, "vault.json"),
		keyFile: filepath.Join(dir, ".master.key"),
	}, nil
}

// BackendName 返回当前加密文件凭据后端标识 "encrypted_file"。
func (f *FileStore) BackendName() string {
	return "encrypted_file"
}

// Get 读取并解密指定引用键 ref 对应的明文凭据；不存在时返回 ErrNotFound。
func (f *FileStore) Get(ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	records, err := f.readVault()
	if err != nil {
		return "", err
	}
	ciphertextB64, ok := records[ref]
	if !ok {
		return "", ErrNotFound
	}
	key, err := f.loadOrCreateKey()
	if err != nil {
		return "", err
	}
	return decryptValue(key, ciphertextB64)
}

// Set 使用 AES-256-GCM 加密 value 并原子写入密文库（拒绝空 ref）。
func (f *FileStore) Set(ref string, value string) error {
	if ref == "" {
		return errors.New("secret ref must not be empty")
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	key, err := f.loadOrCreateKey()
	if err != nil {
		return err
	}
	records, err := f.readVault()
	if err != nil {
		return err
	}
	enc, err := encryptValue(key, value)
	if err != nil {
		return err
	}
	records[ref] = enc
	return f.writeVault(records)
}

// Delete 从密文库中幂等移除指定引用键 ref 的密文记录。
func (f *FileStore) Delete(ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	records, err := f.readVault()
	if err != nil {
		return err
	}
	if _, ok := records[ref]; !ok {
		return nil
	}
	delete(records, ref)
	return f.writeVault(records)
}

// loadOrCreateKey 优先从环境变量 LAGRANGIAN_MASTER_KEY 派生 32 字节主密钥，
// 其次读取本地 0600 `.master.key`，均不存在时生成密码学安全随机密钥并持久化。
func (f *FileStore) loadOrCreateKey() ([]byte, error) {
	if envKey := os.Getenv("LAGRANGIAN_MASTER_KEY"); envKey != "" {
		sum := sha256.Sum256([]byte(envKey))
		return sum[:], nil
	}
	if raw, err := os.ReadFile(f.keyFile); err == nil {
		decoded, decErr := hex.DecodeString(string(raw))
		if decErr == nil && len(decoded) == 32 {
			return decoded, nil
		}
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate master key: %w", err)
	}
	if err := os.WriteFile(f.keyFile, []byte(hex.EncodeToString(key)), 0o600); err != nil {
		return nil, fmt.Errorf("write master key: %w", err)
	}
	return key, nil
}

func (f *FileStore) readVault() (map[string]string, error) {
	data, err := os.ReadFile(f.vault)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	var records map[string]string
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, fmt.Errorf("parse secret vault: %w", err)
	}
	if records == nil {
		records = map[string]string{}
	}
	return records, nil
}

func (f *FileStore) writeVault(records map[string]string) error {
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	tmp := f.vault + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.vault)
}

func encryptValue(key []byte, plaintext string) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

func decryptValue(key []byte, ciphertextB64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(ciphertextB64)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonceSize := gcm.NonceSize()
	if len(raw) < nonceSize {
		return "", errors.New("corrupted secret payload")
	}
	plain, err := gcm.Open(nil, raw[:nonceSize], raw[nonceSize:], nil)
	if err != nil {
		return "", fmt.Errorf("decrypt secret: %w", err)
	}
	return string(plain), nil
}
