package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// envGet は env スライスから name の最後の値を返す。
func envGet(env []string, name string) (string, bool) {
	val, found := "", false
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			val, found = v, true
		}
	}
	return val, found
}

func writeKey(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token-owner")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

var writeEnv = []string{
	"PATH=/usr/bin", "GH_TOKEN=WRITE-TOKEN", "GITHUB_TOKEN=WRITE-TOKEN2",
	"GH_CONFIG_DIR=/home/x/.config/gh", "GITHUB_PAT=hub-conn",
}

// flag なし: env は 1 バイトも変わらない。
func TestApplyGHRead_OffLeavesEnvUntouched(t *testing.T) {
	got := applyGHRead(slices.Clone(writeEnv), "", "")
	if !slices.Equal(got, writeEnv) {
		t.Errorf("env changed with flag off: %q", got)
	}
}

// flag あり: GH_TOKEN は鍵の値、GITHUB_TOKEN は消え、GH_CONFIG_DIR は空の dir になる。
func TestApplyGHRead_On(t *testing.T) {
	key := writeKey(t, "READ-TOKEN\n", 0o600)
	cfgDir := filepath.Join(t.TempDir(), "gh-read", "peer")
	got := applyGHRead(slices.Clone(writeEnv), key, cfgDir)

	if v, _ := envGet(got, "GH_TOKEN"); v != "READ-TOKEN" {
		t.Errorf("GH_TOKEN = %q, want READ-TOKEN", v)
	}
	if _, ok := envGet(got, "GITHUB_TOKEN"); ok {
		t.Error("GITHUB_TOKEN must be removed")
	}
	if v, _ := envGet(got, "GH_CONFIG_DIR"); v != cfgDir {
		t.Errorf("GH_CONFIG_DIR = %q, want %q", v, cfgDir)
	}
	if n := strings.Count(strings.Join(got, "\n"), "WRITE-TOKEN"); n != 0 {
		t.Errorf("write token leaked into env (%d)", n)
	}
	if v, _ := envGet(got, "GITHUB_PAT"); v != "hub-conn" {
		t.Errorf("unrelated env GITHUB_PAT changed: %q", v)
	}
	entries, err := os.ReadDir(cfgDir)
	if err != nil {
		t.Fatalf("config dir not created: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("config dir must be empty, has %d entries", len(entries))
	}
}

// 残っていた hosts.yml は消す (書き込みの token に届かせない)。
func TestApplyGHRead_RemovesStrayHostsYml(t *testing.T) {
	key := writeKey(t, "READ-TOKEN", 0o600)
	cfgDir := t.TempDir()
	hosts := filepath.Join(cfgDir, "hosts.yml")
	if err := os.WriteFile(hosts, []byte("github.com:\n  oauth_token: W\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	applyGHRead(slices.Clone(writeEnv), key, cfgDir)
	if _, err := os.Stat(hosts); !os.IsNotExist(err) {
		t.Errorf("hosts.yml still exists: %v", err)
	}
}

// 鍵が無い・mode 違い・空・dir のときは書き込みの token に戻らない。
func TestApplyGHRead_BadKeyNeverFallsBackToWriteToken(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"missing":   filepath.Join(dir, "nope"),
		"mode 0644": writeKey(t, "READ-TOKEN", 0o644),
		"mode 0640": writeKey(t, "READ-TOKEN", 0o640),
		"mode 0400": writeKey(t, "READ-TOKEN", 0o400),
		"empty":     writeKey(t, " \n", 0o600),
		"directory": dir,
	}
	for name, key := range cases {
		t.Run(name, func(t *testing.T) {
			cfgDir := filepath.Join(t.TempDir(), "gh-read")
			got := applyGHRead(slices.Clone(writeEnv), key, cfgDir)
			if v, ok := envGet(got, "GH_TOKEN"); ok {
				t.Errorf("GH_TOKEN = %q, want unset", v)
			}
			if _, ok := envGet(got, "GITHUB_TOKEN"); ok {
				t.Error("GITHUB_TOKEN must be unset")
			}
			if v, _ := envGet(got, "GH_CONFIG_DIR"); v != cfgDir {
				t.Errorf("GH_CONFIG_DIR = %q, want %q (must not reach shared hosts.yml)", v, cfgDir)
			}
			if strings.Contains(strings.Join(got, "\n"), "WRITE-TOKEN") {
				t.Error("write token leaked into env")
			}
		})
	}
}

func TestValidateGHReadFlag(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if err := validateGHReadFlag("", env(map[string]string{"GITHUB_APP_ID": "1"})); err != nil {
		t.Errorf("flag off must always pass: %v", err)
	}
	if err := validateGHReadFlag("/k/token", env(nil)); err != nil {
		t.Errorf("valid: %v", err)
	}
	if err := validateGHReadFlag("rel/token", env(nil)); err == nil {
		t.Error("relative path must be rejected")
	}
	for _, k := range ghAppEnvs {
		if err := validateGHReadFlag("/k/token", env(map[string]string{k: "x"})); err == nil {
			t.Errorf("%s set together with the flag must be rejected", k)
		}
	}
}

// 鍵ファイルの末尾の改行・空白は値に入らない。
func TestApplyGHRead_KeyIsTrimmed(t *testing.T) {
	key := writeKey(t, "  READ-TOKEN \r\n", 0o600)
	got := applyGHRead(nil, key, t.TempDir())
	if v, _ := envGet(got, "GH_TOKEN"); v != "READ-TOKEN" {
		t.Errorf("GH_TOKEN = %q", v)
	}
}

// spawn した engine から見える env: flag ありで差し替わり、なしで親環境のまま。
func TestSpawnSubprocess_GHRead(t *testing.T) {
	t.Setenv("GH_TOKEN", "WRITE-TOKEN")
	t.Setenv("GITHUB_TOKEN", "WRITE-TOKEN2")
	t.Setenv("GH_CONFIG_DIR", "/shared/gh")
	script := filepath.Join(t.TempDir(), "fake-claude.sh")
	body := "#!/bin/sh\necho \"T=${GH_TOKEN-unset} G=${GITHUB_TOKEN-unset} C=${GH_CONFIG_DIR-unset}\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(cfg *config) string {
		cfg.ClaudeCLI, cfg.Workdir = script, t.TempDir()
		r := &claudeRunner{cfg: cfg}
		cmd, stdin, scanner, err := r.spawnSubprocess(context.Background(), "run-1", "")
		if err != nil {
			t.Fatalf("spawnSubprocess: %v", err)
		}
		var out string
		for scanner.Scan() {
			out += scanner.Text()
		}
		stdin.Close()
		_ = cmd.Wait()
		return out
	}
	if got, want := run(&config{}), "T=WRITE-TOKEN G=WRITE-TOKEN2 C=/shared/gh"; got != want {
		t.Errorf("flag off: %q, want %q", got, want)
	}
	cfgDir := filepath.Join(t.TempDir(), "gh-read")
	key := writeKey(t, "READ-TOKEN\n", 0o600)
	if got, want := run(&config{GHReadTokenFile: key, GHReadConfigDir: cfgDir}), "T=READ-TOKEN G=unset C="+cfgDir; got != want {
		t.Errorf("flag on: %q, want %q", got, want)
	}
	bad := writeKey(t, "READ-TOKEN\n", 0o644)
	if got, want := run(&config{GHReadTokenFile: bad, GHReadConfigDir: cfgDir}), "T=unset G=unset C="+cfgDir; got != want {
		t.Errorf("bad key: %q, want %q", got, want)
	}
}

// hosts.yml を消せない (中身のある dir) 上に鍵も読めなくても、書き込みの token には戻らない。
func TestApplyGHRead_UnremovableHostsYmlAndBadKey(t *testing.T) {
	cfgDir := t.TempDir()
	hosts := filepath.Join(cfgDir, "hosts.yml")
	if err := os.MkdirAll(filepath.Join(hosts, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	got := applyGHRead(slices.Clone(writeEnv), filepath.Join(t.TempDir(), "missing"), cfgDir)
	if v, ok := envGet(got, "GH_TOKEN"); ok {
		t.Errorf("GH_TOKEN present: %q", v)
	}
	if v, _ := envGet(got, "GH_CONFIG_DIR"); v != cfgDir {
		t.Errorf("GH_CONFIG_DIR = %q, want %q", v, cfgDir)
	}
}
