package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lagrangian-dev/lagrangian/internal/core"
	"github.com/lagrangian-dev/lagrangian/internal/platform/paths"
	"github.com/lagrangian-dev/lagrangian/internal/platform/secrets"
)

func TestValidateAPITokenPolicy(t *testing.T) {
	valid := []string{
		"Abcd1234!@",
		"Lagrangian#2026",
		"My_Orbit99!",
	}
	for _, tok := range valid {
		if err := core.ValidateAPIToken(tok); err != nil {
			t.Fatalf("expected %q to be valid, got %v", tok, err)
		}
	}

	invalid := []struct {
		tok    string
		expect string
	}{
		{"", "不能为空"},
		{"Ab1!short", "至少 10 位"},
		{"abcd1234!@", "大写字母"},
		{"ABCD1234!@", "小写字母"},
		{"Abcdefgh!@", "数字"},
		{"Abcd123456", "特殊符号"},
		{"Abcd 1234!@", "空白字符"},
	}
	for _, tc := range invalid {
		err := core.ValidateAPIToken(tc.tok)
		if err == nil {
			t.Fatalf("expected %q to be rejected", tc.tok)
		}
		if !strings.Contains(err.Error(), tc.expect) {
			t.Fatalf("expected error for %q to mention %q, got %v", tc.tok, tc.expect, err)
		}
	}
}

func TestTokenShowSetAndCrossInstanceHotReload(t *testing.T) {
	home := t.TempDir()
	layout, err := paths.Resolve(home)
	if err != nil {
		t.Fatalf("paths.Resolve: %v", err)
	}
	sec, err := secrets.NewFileStore(layout.SecretsDir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	// Simulate running server instance
	runningSvc, err := core.NewService(layout, layout.ConfigFile, sec)
	if err != nil {
		t.Fatalf("NewService running: %v", err)
	}
	defer runningSvc.Close()

	initRes, err := runningSvc.InitSetup(core.SetupInitInput{
		Mode:        "server",
		Port:        19000,
		AuthEnabled: true,
		DataDir:     layout.DataDir,
	})
	if err != nil {
		t.Fatalf("InitSetup: %v", err)
	}
	if err := core.ValidateAPIToken(initRes.GeneratedToken); err != nil {
		t.Fatalf("auto-generated token failed policy: %q -> %v", initRes.GeneratedToken, err)
	}

	// Simulate separate CLI process opening the same home & secret store
	cliSvc, err := core.NewService(layout, layout.ConfigFile, sec)
	if err != nil {
		t.Fatalf("NewService cli: %v", err)
	}
	defer cliSvc.Close()

	// 1. token show returns initial generated token
	var showOut bytes.Buffer
	if err := RunTokenShow(cliSvc, &showOut); err != nil {
		t.Fatalf("RunTokenShow: %v", err)
	}
	if strings.TrimSpace(showOut.String()) != initRes.GeneratedToken {
		t.Fatalf("token show mismatch: got %q want %q", strings.TrimSpace(showOut.String()), initRes.GeneratedToken)
	}

	// 2. token set rejects weak token
	var errOut bytes.Buffer
	if _, err := RunTokenSet(cliSvc, strings.NewReader(""), &errOut, "weak1234", false); err == nil {
		t.Fatalf("expected weak token to be rejected")
	}

	// 3. token set via interactive double-entry succeeds
	customToken := "Orbit@2026#Dev"
	var setOut bytes.Buffer
	setTok, err := RunTokenSet(cliSvc, strings.NewReader(customToken+"\n"+customToken+"\n"), &setOut, "", false)
	if err != nil {
		t.Fatalf("RunTokenSet interactive failed: %v", err)
	}
	if setTok != customToken {
		t.Fatalf("unexpected token returned: %q", setTok)
	}

	// 4. Running server hot-reloads the new token immediately on mismatch without restart!
	if !runningSvc.VerifyToken(customToken) {
		t.Fatalf("running server failed to hot-reload updated token")
	}
	if runningSvc.VerifyToken(initRes.GeneratedToken) {
		t.Fatalf("old token should be rejected after reload")
	}

	// 5. token set --generate produces valid strong token & updates store
	var genOut bytes.Buffer
	genTok, err := RunTokenSet(cliSvc, strings.NewReader(""), &genOut, "", true)
	if err != nil {
		t.Fatalf("RunTokenSet --generate failed: %v", err)
	}
	if err := core.ValidateAPIToken(genTok); err != nil {
		t.Fatalf("generated token failed policy: %q -> %v", genTok, err)
	}
	if !runningSvc.VerifyToken(genTok) {
		t.Fatalf("running server failed to verify newly generated token")
	}
}
