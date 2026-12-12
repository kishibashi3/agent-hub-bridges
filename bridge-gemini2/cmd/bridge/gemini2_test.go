package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testCfg(t *testing.T, auth authMode, tenant string) *config {
	t.Helper()
	return &config{User: "g", Tenant: tenant, AgentHubURL: "http://hub/mcp", GitHubPAT: "secret-pat",
		Auth: auth, APIKey: "k-123", GeminiHomeDir: t.TempDir()}
}

func TestSettingsJSONHasNoSecrets(t *testing.T) {
	for _, a := range []authMode{authLogin, authAPIKey} {
		b, err := settingsJSON(testCfg(t, a, "t1"))
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if strings.Contains(s, "secret-pat") || strings.Contains(s, "k-123") {
			t.Fatalf("secret leaked: %s", s)
		}
		var doc map[string]any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		got := doc["security"].(map[string]any)["auth"].(map[string]any)["selectedType"]
		if got != a.selectedType() {
			t.Fatalf("selectedType = %v", got)
		}
		server := doc["mcpServers"].(map[string]any)[agentHubMCPServer].(map[string]any)
		headers := server["headers"].(map[string]any)
		if got := headers["X-Participant-Id"]; got != "${GEMINI_BRIDGE_PARTICIPANT_ID}" {
			t.Fatalf("X-Participant-Id = %v", got)
		}
		if _, ok := headers["X-User-Id"]; ok {
			t.Fatal("deprecated X-User-Id header is present")
		}
		if !strings.Contains(s, "X-Tenant-Id") {
			t.Fatal("tenant header missing")
		}
	}
	b, _ := settingsJSON(testCfg(t, authLogin, ""))
	if strings.Contains(string(b), "X-Tenant-Id") {
		t.Fatal("tenant header should be absent")
	}
}

func TestWriteSettingsRewritesAuth(t *testing.T) {
	cfg := testCfg(t, authLogin, "")
	for _, a := range []authMode{authLogin, authAPIKey} {
		cfg.Auth = a
		if err := writeSettings(cfg); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(filepath.Join(cfg.GeminiHomeDir, ".gemini", "settings.json"))
		if !strings.Contains(string(b), a.selectedType()) {
			t.Fatalf("auth %s not reflected: %s", a, b)
		}
	}
}

func TestSyncLoginCredsReplacesSymlinkAndKeepsMode(t *testing.T) {
	host, seat := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(host, ".gemini"), 0o700)
	os.WriteFile(filepath.Join(host, ".gemini", "oauth_creds.json"), []byte(`{"a":1}`), 0o644)
	if err := syncLoginCreds(host, seat); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(seat, ".gemini", "oauth_creds.json")
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
	os.WriteFile(filepath.Join(host, ".gemini", "oauth_creds.json"), []byte(`{"a":2}`), 0o600)
	if err := syncLoginCreds(host, seat); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != `{"a":2}` {
		t.Fatalf("not refreshed: %s", b)
	}
	if err := syncLoginCreds(t.TempDir(), seat); err == nil {
		t.Fatal("want error when host creds missing")
	}
}

func TestBuildEnv(t *testing.T) {
	base := []string{"PATH=/bin", "HOME=/old", "GITHUB_PAT=old", "GEMINI_API_KEY=parent", envTenantID + "=old", envParticipantID + "=old"}
	cfg := testCfg(t, authLogin, "")
	env := strings.Join(buildEnv(base, cfg), "\n")
	if strings.Contains(env, "GEMINI_API_KEY") || strings.Contains(env, "HOME=/old") || strings.Contains(env, envTenantID) {
		t.Fatalf("bad env: %s", env)
	}
	if !strings.Contains(env, "GITHUB_PAT=secret-pat") || !strings.Contains(env, "HOME="+cfg.GeminiHomeDir) {
		t.Fatalf("missing overrides: %s", env)
	}
	if !strings.Contains(env, envParticipantID+"="+cfg.User) || strings.Count(env, envParticipantID+"=") != 1 {
		t.Fatalf("participant override: %s", env)
	}
	cfg = testCfg(t, authAPIKey, "t1")
	env = strings.Join(buildEnv(base, cfg), "\n")
	if !strings.Contains(env, "GEMINI_API_KEY=k-123") || strings.Count(env, "GEMINI_API_KEY") != 1 || !strings.Contains(env, envTenantID+"=t1") {
		t.Fatalf("api-key env: %s", env)
	}
}

func TestReadAPIKeyFile(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "k")
	os.WriteFile(p, []byte("abc\n"), 0o644)
	os.Chmod(p, 0o644)
	if _, err := readAPIKeyFile(p); err == nil {
		t.Fatal("0644 must be rejected")
	}
	os.Chmod(p, 0o600)
	if k, err := readAPIKeyFile(p); err != nil || k != "abc" {
		t.Fatalf("%q %v", k, err)
	}
	if _, err := readAPIKeyFile(""); err == nil {
		t.Fatal("empty path must fail")
	}
	if _, err := readAPIKeyFile("rel"); err == nil {
		t.Fatal("relative path must fail")
	}
}

func TestParseConfig(t *testing.T) {
	env := map[string]string{"AGENT_HUB_URL": "http://h", "GITHUB_PAT": "p"}
	get := func(k string) string { return env[k] }
	if _, err := parseConfig([]string{}, get, "/h"); err == nil {
		t.Fatal("participant required")
	}
	if _, err := parseConfig([]string{"-p", "g", "--gemini-auth=api-key"}, get, "/h"); err == nil {
		t.Fatal("api-key needs file")
	}
	if _, err := parseConfig([]string{"-p", "g", "--gemini-auth=bogus"}, get, "/h"); err == nil {
		t.Fatal("bad auth")
	}
	cfg, err := parseConfig([]string{"-p", "g", "--workdir", t.TempDir()}, get, "/h")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth != authLogin || cfg.GeminiHomeDir != "/h/.agent-hub/gemini-home/g" {
		t.Fatalf("%+v", cfg)
	}
	cfg, err = parseConfig([]string{"-p", "g", "--tenant", "t", "--workdir", t.TempDir()}, get, "/h")
	if err != nil || !strings.HasSuffix(cfg.GeminiHomeDir, "/t__g") {
		t.Fatalf("%v %+v", err, cfg)
	}
}
