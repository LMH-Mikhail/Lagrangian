// Package paths 按操作系统惯例（Linux XDG、macOS Application Support、Windows %APPDATA%）
// 解析配置、数据、数据库、附件与凭据目录，零硬编码个人或宿主路径。
package paths

import (
	"os"
	"path/filepath"
	"runtime"
)

// AppDirName 是 macOS/Windows 下默认应用目录名称（Linux 遵循小写惯例 "lagrangian"）。
const AppDirName = "Lagrangian"

// Layout 描述单个 Lagrangian 实例解析后的全套文件系统目录与关键文件路径。
type Layout struct {
	ConfigDir      string
	ConfigFile     string
	DataDir        string
	DBPath         string
	AttachmentsDir string
	SecretsDir     string
}

// Resolve 按当前操作系统规范计算默认目录布局。
// 当传入 explicitHome 或设置环境变量 LAGRANGIAN_HOME 时，所有配置、数据与凭据均收敛到该便携目录下。
func Resolve(explicitHome string) (Layout, error) {
	home := explicitHome
	if home == "" {
		home = os.Getenv("LAGRANGIAN_HOME")
	}
	if home != "" {
		abs, err := filepath.Abs(home)
		if err != nil {
			return Layout{}, err
		}
		return Layout{
			ConfigDir:      abs,
			ConfigFile:     filepath.Join(abs, "config.yaml"),
			DataDir:        filepath.Join(abs, "data"),
			DBPath:         filepath.Join(abs, "data", "lagrangian.sqlite"),
			AttachmentsDir: filepath.Join(abs, "data", "attachments"),
			SecretsDir:     filepath.Join(abs, "secrets"),
		}, nil
	}

	cfgBase, err := os.UserConfigDir()
	if err != nil {
		return Layout{}, err
	}
	dataBase, err := userDataDir(cfgBase)
	if err != nil {
		return Layout{}, err
	}

	dirName := AppDirName
	if runtime.GOOS == "linux" {
		dirName = "lagrangian"
	}

	cfgDir := filepath.Join(cfgBase, dirName)
	dataDir := filepath.Join(dataBase, dirName)

	return Layout{
		ConfigDir:      cfgDir,
		ConfigFile:     filepath.Join(cfgDir, "config.yaml"),
		DataDir:        dataDir,
		DBPath:         filepath.Join(dataDir, "lagrangian.sqlite"),
		AttachmentsDir: filepath.Join(dataDir, "attachments"),
		SecretsDir:     filepath.Join(dataDir, "secrets"),
	}, nil
}

func userDataDir(configBase string) (string, error) {
	switch runtime.GOOS {
	case "darwin", "windows":
		return configBase, nil
	default:
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
			return xdg, nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".local", "share"), nil
	}
}
