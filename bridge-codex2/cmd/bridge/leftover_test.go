package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

// startMarked は env に runID の印 (runID が "" なら印なし) を付けて script を起動する。
// 終わったら reap されるよう Wait を goroutine で回す。テストの終わりに必ず止める。
// alive は pid が生きていて zombie でないかを返す。
// 便の印を持つものだけが対象になる。別の便・別の bridge の印、前方一致するだけの印、印なしは対象外。
// 既定 (kill=false) では止めずにログに出す。
// 有効 (kill=true) では止める。SIGTERM を無視するものは猶予の後に SIGKILL する。
// waitLeftoverGone は pid が消える (または zombie になる) まで待つ。残っていれば kill して失敗にする。
// writeLeftoverFakeCodex は prompt を読み切った後、ツールの `setsid ... &` のように子を起動して
// pid を pidPath に書き、gate が "" でなければそのファイルができるまで待ってから終わる codex CLI 代替を書く。
// (codex はコマンドごとにそのシェルのプロセスグループを片付けるので、残るのは setsid したものだけ)
func writeLeftoverFakeCodex(t *testing.T, pidPath, gate string) string {
	t.Helper()
	wait := ""
	if gate != "" {
		wait = fmt.Sprintf("while [ ! -e '%s' ]; do sleep 0.05; done\n", gate)
	}
	path := filepath.Join(t.TempDir(), "fake-codex-leftover")
	script := fmt.Sprintf("#!/bin/sh\ncat > /dev/null\nsetsid sleep 30 >/dev/null 2>&1 &\necho $! > '%s'\n%sexit 0\n", pidPath, wait)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func leftoverRunner(t *testing.T, script string, reap bool) *codexRunner {
	t.Helper()
	dir := t.TempDir()
	return newCodexRunner(&config{
		User:              "leftover-test",
		CodexCLI:          script,
		Workdir:           dir,
		CodexHomeDir:      dir,
		SubprocessTimeout: 10 * time.Second,
		ScannerBufferSize: 64 * 1024,
		ReapLeftovers:     reap,
	})
}

// engine が終わった後に残った、その便の子は、有効なら止まる。
func TestQuery_ReapLeftovers_StopsChildAfterEngineExit(t *testing.T) {
	requireLeftoverSetsid(t)
	pidPath := filepath.Join(t.TempDir(), "child.pid")
	r := leftoverRunner(t, writeLeftoverFakeCodex(t, pidPath, ""), true)

	if _, err := r.query(context.Background(), "start a server", "", nil); err != nil {
		t.Fatalf("query: %v", err)
	}
	waitLeftoverGone(t, waitLeftoverPID(t, pidPath), 3*time.Second)
}

// 既定 (無効) では engine の後に残った子を止めず、ログに出す。
func TestQuery_ReapLeftoversOff_LogsOnly(t *testing.T) {
	requireLeftoverSetsid(t)
	logs := captureLeftoverLogs(t)
	pidPath := filepath.Join(t.TempDir(), "child.pid")
	r := leftoverRunner(t, writeLeftoverFakeCodex(t, pidPath, ""), false)

	if _, err := r.query(context.Background(), "start a server", "", nil); err != nil {
		t.Fatalf("query: %v", err)
	}
	child := waitLeftoverPID(t, pidPath)
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	if !alive(child) {
		t.Fatalf("child %d was stopped with --reap-leftovers off", child)
	}
	if out := logs.String(); !strings.Contains(out, "not stopped") || !strings.Contains(out, strconv.Itoa(child)) {
		t.Errorf("log should name the leftover child: %s", out)
	}
}

// operator GO の条件: 便の途中で動いている子は止めない。
// 便 A の engine が子を立てて動いている間に別の便が終わって回収しても、A の子は止まらない。
// A の engine が終わった後に、A の回収で初めて止まる。
func TestQuery_ChildOfRunningRunNotStopped(t *testing.T) {
	requireLeftoverSetsid(t)
	tmp := t.TempDir()
	pidA, gateA := filepath.Join(tmp, "a.pid"), filepath.Join(tmp, "a.gate")
	rA := leftoverRunner(t, writeLeftoverFakeCodex(t, pidA, gateA), true)

	doneA := make(chan error, 1)
	go func() {
		_, err := rA.query(context.Background(), "A", "", nil)
		doneA <- err
	}()
	childA := waitLeftoverPID(t, pidA)

	pidB := filepath.Join(tmp, "b.pid")
	rB := leftoverRunner(t, writeLeftoverFakeCodex(t, pidB, ""), true)
	if _, err := rB.query(context.Background(), "B", "", nil); err != nil {
		t.Fatalf("query B: %v", err)
	}
	waitLeftoverGone(t, waitLeftoverPID(t, pidB), 3*time.Second)

	time.Sleep(200 * time.Millisecond)
	if !alive(childA) {
		t.Fatalf("child %d of the running run was stopped by another run's reap", childA)
	}
	select {
	case err := <-doneA:
		t.Fatalf("run A ended before the gate: %v", err)
	default:
	}

	if err := os.WriteFile(gateA, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-doneA; err != nil {
		t.Fatalf("query A: %v", err)
	}
	waitLeftoverGone(t, childA, 3*time.Second)
}

// engine に印が渡り、親環境の同名の値は上書きされる。
func TestQuery_SetsEngineRunEnv(t *testing.T) {
	t.Setenv(bridge.EngineRunEnv, "parent-value")
	dir := t.TempDir()
	out := filepath.Join(dir, "env.out")
	script := filepath.Join(dir, "fake-codex.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > /dev/null\nenv | grep '^"+bridge.EngineRunEnv+"=' > '"+out+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := leftoverRunner(t, script, false)
	if _, err := r.query(context.Background(), "hi", "", nil); err != nil {
		t.Fatalf("query: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], bridge.EngineRunEnv+"=leftover-test-"+strconv.Itoa(os.Getpid())+"-") {
		t.Errorf("engine env lines = %q, want one run mark for this bridge", lines)
	}
}

// detach の見届け役 (と処理) には印を渡さない。便の終わりに止められないようにする。
func TestDetach_SupervisorDoesNotInheritRunMark(t *testing.T) {
	dir := setDetachEnv(t)
	t.Setenv(bridge.EngineRunEnv, "run-detach")
	rec := startDetach(t, dir, "--", "echo mark=${"+bridge.EngineRunEnv+"-unset}")
	if res := waitDone(t, dir, rec); res.ExitCode != 0 {
		t.Fatalf("result = %+v", res)
	}
	if tail := readTail(rec.LogPath, 1000); tail != "mark=unset" {
		t.Errorf("detached command saw %q, want mark=unset", tail)
	}
}

func TestResolveReapLeftovers(t *testing.T) {
	cases := []struct {
		name            string
		flagSet, flagV  bool
		env             string
		want, wantError bool
	}{
		{"default", false, false, "", false, false},
		{"env on", false, false, "1", true, false},
		{"env off", false, false, "false", false, false},
		{"flag wins over env", true, false, "1", false, false},
		{"flag on", true, true, "", true, false},
		{"bad env", false, false, "yes-please", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(reapLeftoversEnv, c.env)
			got, err := resolveReapLeftovers(c.flagSet, c.flagV)
			if (err != nil) != c.wantError || got != c.want {
				t.Errorf("got %v, %v; want %v, error=%v", got, err, c.want, c.wantError)
			}
		})
	}
}

// exec の途中のプロセスは environ が空や途中までで読め、印が見えないことがある (CI で
// TestQuery_ReapLeftoversOff_LogsOnly が落ちた原因)。collectLeftovers は 2 回目の走査で見つける。
// 手元では /proc の走査が子に届く前に exec が終わって再現しないので、読み出しを差し替えて
// 1 回目の読みを空・途中までにする。差し替える前の本物の読みが exec の途中に当たることもあるので、
// 先に exec の完了を待つ。
// waitExecMarked は pid が comm への exec を終え、environ に run の印が見えるまで待つ。
// exec の前の sh にも印があるので、印だけを待つと、直後の読みが exec の途中に当たりうる。
// comm を先に読むので、comm が変わった後に見えた印は exec 後のもの。

func startMarked(t *testing.T, runID, script string) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = bridge.EnvWithout(os.Environ(), bridge.EngineRunEnv)
	if runID != "" {
		cmd.Env = append(cmd.Env, bridge.EngineRunEnvEntry(runID))
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func alive(pid int) bool {
	return syscall.Kill(pid, 0) == nil && !bridge.IsZombie(pid)
}

type leftoverLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *leftoverLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *leftoverLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLeftoverLogs(t *testing.T) *leftoverLogBuffer {
	t.Helper()
	var buf leftoverLogBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func waitLeftoverPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("child pid not written to %s", path)
	return 0
}

func waitLeftoverGone(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if !alive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("process %d still alive", pid)
}

func requireLeftoverSetsid(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not available")
	}
}

// ── runner の経路 ─────────────────────────────────────────────────────── //
