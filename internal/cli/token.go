package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/lagrangian-dev/lagrangian/internal/core"
)

// RunTokenShow prints the current active API token from the platform secret store.
func RunTokenShow(svc *core.Service, out io.Writer) error {
	tok, authEnabled, err := svc.GetAPIToken()
	if err != nil {
		return err
	}
	if !authEnabled {
		fmt.Fprintln(out, "当前实例未启用 Bearer Token 接口鉴权（auth_enabled=false）。")
		fmt.Fprintln(out, "如需启用并设置访问令牌，请执行: lagrangian-server token set")
		return nil
	}
	fmt.Fprintln(out, tok)
	return nil
}

// RunTokenSet updates the API token via positional argument, --generate, or
// interactive prompt (with double-entry confirmation when entered interactively).
func RunTokenSet(svc *core.Service, in io.Reader, out io.Writer, argToken string, generate bool) (string, error) {
	if !svc.IsInitialized() {
		return "", core.ErrNotSetup
	}

	if generate {
		tok, err := svc.SetAPIToken("", true)
		if err != nil {
			return "", err
		}
		fmt.Fprintln(out, "已生成并更新访问令牌（运行中的服务端无需重启，2 秒内自动生效）：")
		fmt.Fprintln(out, tok)
		return tok, nil
	}

	candidate := strings.TrimSpace(argToken)
	if candidate == "" {
		reader := bufio.NewReader(in)
		fmt.Fprintln(out, "令牌强度要求：至少 10 位，不含空白字符，且同时包含大写字母、小写字母、数字和特殊符号。")
		first, err := promptOptional(reader, out, "请输入新的访问令牌")
		if err != nil {
			return "", err
		}
		if err := core.ValidateAPIToken(first); err != nil {
			return "", err
		}
		second, err := promptOptional(reader, out, "请再次输入以确认")
		if err != nil {
			return "", err
		}
		if first != second {
			return "", errors.New("两次输入的访问令牌不一致")
		}
		candidate = first
	}

	tok, err := svc.SetAPIToken(candidate, false)
	if err != nil {
		return "", err
	}
	fmt.Fprintln(out, "访问令牌已更新（运行中的服务端无需重启，2 秒内自动生效）。")
	return tok, nil
}
