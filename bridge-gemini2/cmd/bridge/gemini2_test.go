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

func TestWriteAgySettings(t *testing.T) {
	cfg := testCfg(t, authLogin, "t1")
	if err := writeSettings(cfg); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.GeminiHomeDir, ".gemini", "config", "mcp_config.json")
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Mode().Perm() != 0o600 {
		t.Fatalf("config permissions: %o", stat.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Servers map[string]struct {
			URL     string            `json:"serverUrl"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	server := doc.Servers[agentHubMCPServer]
	if server.URL != cfg.AgentHubURL || server.Headers["Authorization"] != "Bearer secret-pat" ||
		server.Headers["X-Participant-Id"] != cfg.User || server.Headers["X-Tenant-Id"] != cfg.Tenant {
		t.Fatal("agy config is missing hub connection fields")
	}
	cfg.Tenant = ""
	data, err = settingsJSON(cfg, data)
	if err != nil || strings.Contains(string(data), "X-Tenant-Id") {
		t.Fatal("agy config with no tenant must omit the tenant header")
	}
}

func TestBuildEnv(t *testing.T) {
	cfg := testCfg(t, authLogin, "")
	base := []string{"PATH=/bin", "HOME=/old", "GITHUB_PAT=old", "GEMINI_API_KEY=parent", "XDG_CONFIG_HOME=/old/config"}
	got := strings.Join(buildEnv(base, cfg), "\n")
	want := "PATH=/bin\nHOME=" + cfg.GeminiHomeDir + "\nXDG_CONFIG_HOME=" + filepath.Join(cfg.GeminiHomeDir, ".config")
	if got != want {
		t.Fatal("agy environment does not match the seat configuration")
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
