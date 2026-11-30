package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestScopeLimits(t *testing.T) {
	dir := t.TempDir()
	write := func(name, v string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := scopeLimits(dir); got != nil {
		t.Errorf("no files: %v", got)
	}
	write("memory.max", "max\n")
	write("cpu.max", "max 100000\n")
	if got := scopeLimits(dir); got != nil {
		t.Errorf("unlimited: %v", got)
	}
	write("memory.max", "2147483648\n")
	write("cpu.max", "200000 100000\n")
	want := [][]string{{"MemoryMax", "t", "2147483648"}, {"CPUQuotaPerSecUSec", "t", "2000000"}}
	if got := scopeLimits(dir); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestReadCgroupPath(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cgroup")
	_ = os.WriteFile(p, []byte("1:name=x:/a\n0::/system.slice/b.service\n"), 0o600)
	if got, err := readCgroupPath(p); err != nil || got != "/system.slice/b.service" {
		t.Errorf("got %q, %v", got, err)
	}
	_ = os.WriteFile(p, []byte("1:name=x:/a\n"), 0o600)
	if _, err := readCgroupPath(p); err == nil {
		t.Error("cgroup v1 should be an error")
	}
}

// 移せないときも処理は走り、その旨が detach の表示と出力の両方に出る。
func TestDetach_ScopeFailure_RunsAndWarns(t *testing.T) {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("not booted with systemd")
	}
	dir := setDetachEnv(t)
	t.Setenv(detachScopeEnv, "on")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir()) // bus が無い
	var out, errOut strings.Builder
	if code := runDetach([]string{"--", "echo ran"}, &out, &errOut); code != 0 {
		t.Fatalf("code=%d %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "warning: not moved to a separate systemd scope") {
		t.Errorf("stdout = %q", out.String())
	}
	recs, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	var rec detachRecord
	for _, r := range recs {
		if !strings.HasSuffix(r, ".done.json") {
			if err := readJSONFile(r, &rec); err != nil {
				t.Fatal(err)
			}
		}
	}
	if res := waitDone(t, dir, rec); res.ExitCode != 0 {
		t.Errorf("exit = %d", res.ExitCode)
	}
	log, _ := os.ReadFile(rec.LogPath)
	if !strings.Contains(string(log), "could not move to a separate systemd scope") || !strings.Contains(string(log), "ran") {
		t.Errorf("log = %q", log)
	}
}

// 停止コマンドは XDG_RUNTIME_DIR 込みで表示する (system unit の bridge の中では未設定のため)。
func TestDescribeDetachScope_StopCommand(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"", fmt.Sprintf("/run/user/%d", os.Getuid())},
		{"/custom/run", "/custom/run"},
	} {
		t.Setenv("XDG_RUNTIME_DIR", tc.env)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(w, "ok")
		w.Close()
		got := describeDetachScope(r, "x1")
		r.Close()
		want := "unit: agent-hub-detach-x1.scope (stop with: XDG_RUNTIME_DIR=" + tc.want +
			" systemctl --user stop agent-hub-detach-x1.scope)\n"
		if got != want {
			t.Errorf("env %q: got %q want %q", tc.env, got, want)
		}
	}
}

// 無効時は scope の行を出さず、pipe の env も fd も処理に引き継がない。
func TestDetach_ScopeOff_NoLineAndNoPipeLeak(t *testing.T) {
	dir := setDetachEnv(t)
	var out, errOut strings.Builder
	if code := runDetach([]string{"--", "echo env=[$" + detachReadyFDEnv + "]; readlink /proc/self/fd/3 || true"}, &out, &errOut); code != 0 {
		t.Fatalf("code=%d %s", code, errOut.String())
	}
	if strings.Contains(out.String(), "scope") {
		t.Errorf("stdout = %q", out.String())
	}
	recs, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	id := strings.TrimSuffix(filepath.Base(recs[0]), ".log")
	waitDone(t, dir, detachRecord{ID: id})
	log, _ := os.ReadFile(recs[0])
	if !strings.Contains(string(log), "env=[]") || strings.Contains(string(log), "pipe:") {
		t.Errorf("log = %q", log)
	}
}

// 実際に scope に移り、処理も同じ scope に入る。user manager が要るので、明示したときだけ走らせる。
func TestDetach_MovesToScope_Live(t *testing.T) {
	if os.Getenv("AGENT_HUB_TEST_SYSTEMD") != "1" {
		t.Skip("set AGENT_HUB_TEST_SYSTEMD=1 to run against the real systemd --user")
	}
	dir := setDetachEnv(t)
	t.Setenv(detachScopeEnv, "on")
	rec := startDetach(t, dir, "--", "cat /proc/self/cgroup; cat /proc/$PPID/cgroup")
	if res := waitDone(t, dir, rec); res.ExitCode != 0 {
		t.Fatalf("exit = %d", res.ExitCode)
	}
	log, _ := os.ReadFile(rec.LogPath)
	if n := strings.Count(string(log), fmt.Sprintf("/%s\n", detachScopeName(rec.ID))); n != 2 {
		t.Errorf("want command and supervisor in the scope, log = %q", log)
	}
}
