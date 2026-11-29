package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func TestStateKey(t *testing.T) {
	if got := (&config{User: "bot"}).stateKey(); got != "bot" {
		t.Errorf("no tenant: got %q", got)
	}
	if got := (&config{User: "bot", Tenant: "kaz"}).stateKey(); got != "kaz__bot" {
		t.Errorf("tenant: got %q", got)
	}
}

func TestValidateTenantForFileName(t *testing.T) {
	for _, ok := range []string{"", "kaz", "test-tenant_1"} {
		if err := validateTenantForFileName(ok); err != nil {
			t.Errorf("%q: unexpected error %v", ok, err)
		}
	}
	for _, bad := range []string{".", "..", "a/b", `a\b`} {
		if err := validateTenantForFileName(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

// TestMigrateStateFiles: 旧名の journal / detach spool / codex-home を tenant 付きの名前へ移し、
// 旧ファイル・ディレクトリは .pre-tenant として残す。2 回目の起動では何もしない。
func TestMigrateStateFiles(t *testing.T) {
	dir := t.TempDir()
	codexHomeParent := t.TempDir()
	cfg := &config{
		User:         "bot",
		Tenant:       "kaz",
		JournalDir:   dir,
		CodexHomeDir: filepath.Join(codexHomeParent, "kaz__bot"),
	}

	// 旧名のファイル・ディレクトリを作成
	oldJournal := filepath.Join(dir, cfg.User+".journal")
	oldDetachDir := filepath.Join(dir, "detached", cfg.User)
	oldCodexHome := filepath.Join(codexHomeParent, cfg.User)

	writeFile(t, oldJournal, "journal\n", 0o600)
	writeFile(t, filepath.Join(oldDetachDir, "test.spool"), "detach\n", 0o600)
	writeFile(t, filepath.Join(oldCodexHome, "config.toml"), "codex\n", 0o600)

	migrateStateFiles(cfg)

	// journal ファイルの確認
	newJournal := filepath.Join(dir, "kaz__bot.journal")
	if got := readFile(t, newJournal); got != "journal\n" {
		t.Errorf("%s = %q; want %q", newJournal, got, "journal\n")
	}
	if got := readFile(t, oldJournal+preTenantSuffix); got != "journal\n" {
		t.Errorf("backup %s = %q; want %q", oldJournal+preTenantSuffix, got, "journal\n")
	}
	if _, err := os.Stat(oldJournal); !os.IsNotExist(err) {
		t.Errorf("legacy %s must not remain under its old name: %v", oldJournal, err)
	}

	// detach spool ディレクトリの確認
	newDetachDir := filepath.Join(dir, "detached", "kaz__bot")
	if got := readFile(t, filepath.Join(newDetachDir, "test.spool")); got != "detach\n" {
		t.Errorf("%s/test.spool = %q; want %q", newDetachDir, got, "detach\n")
	}
	if _, err := os.Stat(oldDetachDir); !os.IsNotExist(err) {
		t.Errorf("legacy %s must not remain under its old name: %v", oldDetachDir, err)
	}

	// codex-home ディレクトリの確認
	newCodexHome := filepath.Join(codexHomeParent, "kaz__bot")
	if got := readFile(t, filepath.Join(newCodexHome, "config.toml")); got != "codex\n" {
		t.Errorf("%s/config.toml = %q; want %q", newCodexHome, got, "codex\n")
	}
	if _, err := os.Stat(oldCodexHome); !os.IsNotExist(err) {
		t.Errorf("legacy %s must not remain under its old name: %v", oldCodexHome, err)
	}

	// 移行後に新しい記録が進んでから旧名のファイルが再び現れても、上書きしない
	writeFile(t, newJournal, "newer\n", 0o600)
	writeFile(t, oldJournal, "stale\n", 0o600)
	migrateStateFiles(cfg)
	if got := readFile(t, newJournal); got != "newer\n" {
		t.Errorf("tenant-scoped journal overwritten: %q", got)
	}
	if got := readFile(t, oldJournal); got != "stale\n" {
		t.Errorf("legacy journal must be left untouched: %q", got)
	}
}

// TestMigrateStateFiles_NoTenant: tenant 未指定なら従来の名前のまま何もしない。
func TestMigrateStateFiles_NoTenant(t *testing.T) {
	dir := t.TempDir()
	cfg := &config{User: "bot", JournalDir: dir, CodexHomeDir: filepath.Join(dir, "bot")}
	oldJournal := filepath.Join(dir, "bot.journal")
	writeFile(t, oldJournal, "journal\n", 0o600)
	migrateStateFiles(cfg)
	if got := readFile(t, oldJournal); got != "journal\n" {
		t.Errorf("journal = %q", got)
	}
}

// TestStateFiles_TenantsDoNotShare: 同名 user でも tenant が違えば別ファイル・ディレクトリになり、
// 一方の起動が他方の記録に影響しない。
func TestStateFiles_TenantsDoNotShare(t *testing.T) {
	dir := t.TempDir()
	a := &config{User: "bot", Tenant: "a"}
	b := &config{User: "bot", Tenant: "b"}
	if newJournal(a.stateKey()).path == newJournal(b.stateKey()).path {
		t.Error("same journal path for different tenants")
	}
	if cursorPath(a.stateKey()) == cursorPath(b.stateKey()) {
		t.Error("same cursor path for different tenants")
	}
	// detach dir と codex-home も異なることを確認
	detachDirA := filepath.Join(dir, "detached", a.stateKey())
	detachDirB := filepath.Join(dir, "detached", b.stateKey())
	if detachDirA == detachDirB {
		t.Error("same detach dir for different tenants")
	}
	codexHomeA := filepath.Join(dir, "codex-home", a.stateKey())
	codexHomeB := filepath.Join(dir, "codex-home", b.stateKey())
	if codexHomeA == codexHomeB {
		t.Error("same codex-home for different tenants")
	}
}
