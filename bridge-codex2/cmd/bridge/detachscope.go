// detachscope.go — detach の見届け役を bridge の cgroup から別の unit に移す (issue #502)
//
// 背景: 見届け役は setsid で claude のプロセス木から外れるが、cgroup は bridge の unit の中に残る。
// bridge が systemd 管理下 (KillMode=control-group、既定) だと、restart / idle 終了で見届け役と処理も
// 止められ、成果と終了コードが失われる。
//
// 対処: 見届け役 (detach-run) は処理を起動する前に、自分自身を systemd --user の transient scope
// (agent-hub-detach-<id>.scope) に移す。scope は既存のプロセスを入れる unit なので、pid・env・cwd・
// 出力先は変わらず、処理はその後に起動するので同じ scope に入る。bridge の unit は変えない
// (claude は bridge の cgroup に残り、これまでどおり unit と一緒に止まる)。
//
//   - bridge の unit の MemoryMax / CPUQuota から外れるので、今の cgroup の memory.max / cpu.max と
//     同じ値を scope にも付ける (共有ではなく scope ごとの上限になる)
//   - 移せなかったとき (busctl が無い、user manager が居ない等) は従来どおり元の cgroup で処理を
//     走らせ、その旨を detach の表示と処理の出力に書く (黙って縮退させない)
//   - systemd で起動していない環境 (macOS・コンテナ等) では何もしない
//   - AGENT_HUB_DETACH_SCOPE=off で無効にできる
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// detachScopeEnv を off にすると scope に移さない。
	detachScopeEnv = "AGENT_HUB_DETACH_SCOPE"
	// detachReadyFDEnv は見届け役が detach に結果を返す pipe の fd 番号。detach だけが渡す。
	detachReadyFDEnv = "AGENT_HUB_DETACH_READY_FD"

	detachScopePrefix = "agent-hub-detach-"
	// detachScopeTimeout は busctl と、cgroup が変わるのを待つ時間を合わせた上限。
	detachScopeTimeout = 5 * time.Second
	// detachReadyTimeout は detach が見届け役の報告を待つ上限。detachScopeTimeout より長くとる。
	detachReadyTimeout = 8 * time.Second
)

// detachScopeWanted は scope に移す対象の環境かを返す。
func detachScopeWanted() bool {
	if strings.EqualFold(os.Getenv(detachScopeEnv), "off") {
		return false
	}
	_, err := os.Stat("/run/systemd/system") // sd_booted(3) と同じ判定
	return err == nil
}

func detachScopeName(id string) string { return detachScopePrefix + id + ".scope" }

// userRuntimeDir は user manager の bus がある directory を返す。
// system unit には XDG_RUNTIME_DIR が無いので、そのときは既定の場所にする。
func userRuntimeDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return dir
	}
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}

// detachStopCommand は scope を止めるコマンドを返す。XDG_RUNTIME_DIR が無いシェル
// (system unit の bridge が起動した claude 等) でもそのまま実行できる形にする。
func detachStopCommand(id string) string {
	return "XDG_RUNTIME_DIR=" + userRuntimeDir() + " systemctl --user stop " + detachScopeName(id)
}

// moveSelfToScope は自分 (見届け役) を scope に移し、cgroup が変わったのを確かめて戻る。
func moveSelfToScope(id string) error {
	deadline := time.Now().Add(detachScopeTimeout)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	before, err := readCgroupPath("/proc/self/cgroup")
	if err != nil {
		return err
	}
	runtimeDir := userRuntimeDir()
	if _, err := os.Stat(filepath.Join(runtimeDir, "bus")); err != nil {
		return fmt.Errorf("no user bus (is linger enabled?): %w", err)
	}
	name := detachScopeName(id)
	props := []string{
		"PIDs", "au", "1", strconv.Itoa(os.Getpid()),
		"Description", "s", "agent-hub detach (codex) " + id,
		"CollectMode", "s", "inactive-or-failed",
	}
	n := 3
	for _, p := range scopeLimits(filepath.Join("/sys/fs/cgroup", before)) {
		props = append(props, p...)
		n++
	}
	args := []string{"--user", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
		"org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
		name, "fail", strconv.Itoa(n)}
	args = append(append(args, props...), "0")
	cmd := exec.CommandContext(ctx, "busctl", args...)
	cmd.Env = append(envWithout(envWithout(os.Environ(), "XDG_RUNTIME_DIR"), "DBUS_SESSION_BUS_ADDRESS"),
		"XDG_RUNTIME_DIR="+runtimeDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("busctl: %w: %s", err, strings.TrimSpace(string(out)))
	}
	// StartTransientUnit は job を積んで戻る。移ったのを見てから処理を起動する
	// (先に起動すると処理だけ元の cgroup に残る)。
	for {
		if cur, err := readCgroupPath("/proc/self/cgroup"); err == nil && filepath.Base(cur) == name {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("timed out waiting for the cgroup to change")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// readCgroupPath は /proc/<pid>/cgroup から cgroup v2 のパスを返す。
func readCgroupPath(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok {
			return p, nil
		}
	}
	return "", errors.New("not on cgroup v2")
}

// scopeLimits は cgroupDir の memory.max / cpu.max を busctl の property 引数にする。上限が無ければ含めない。
func scopeLimits(cgroupDir string) [][]string {
	var out [][]string
	if data, err := os.ReadFile(filepath.Join(cgroupDir, "memory.max")); err == nil {
		if v, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64); err == nil {
			out = append(out, []string{"MemoryMax", "t", strconv.FormatUint(v, 10)})
		}
	}
	if data, err := os.ReadFile(filepath.Join(cgroupDir, "cpu.max")); err == nil {
		if f := strings.Fields(string(data)); len(f) == 2 {
			quota, err1 := strconv.ParseUint(f[0], 10, 64)
			period, err2 := strconv.ParseUint(f[1], 10, 64)
			if err1 == nil && err2 == nil && period > 0 {
				out = append(out, []string{"CPUQuotaPerSecUSec", "t", strconv.FormatUint(quota*1_000_000/period, 10)})
			}
		}
	}
	return out
}

// enterDetachScope は見届け役が処理を起動する前に呼ぶ。scope に移し、結果を detach に 1 行で返す。
// 失敗しても処理は走らせる。
func enterDetachScope(id string) {
	ready := openReadyPipe()
	if ready != nil {
		defer ready.Close()
	}
	msg := ""
	if detachScopeWanted() {
		if err := moveSelfToScope(id); err != nil {
			fmt.Fprintf(os.Stderr, "[detach-run] warning: could not move to a separate systemd scope; "+
				"this command stops if the bridge unit stops (issue #502): %v\n", err)
			msg = "failed: " + strings.ReplaceAll(err.Error(), "\n", " ")
		} else {
			msg = "ok"
		}
	}
	if ready != nil {
		fmt.Fprintln(ready, msg)
	}
}

// openReadyPipe は detach が渡した pipe を開く。処理に引き継がないよう env を消し、CLOEXEC を付ける。
func openReadyPipe() *os.File {
	v := os.Getenv(detachReadyFDEnv)
	_ = os.Unsetenv(detachReadyFDEnv)
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "detach-ready")
}

// describeDetachScope は見届け役の報告を読み、detach の表示に足す 1 行を返す (足すものが無ければ "")。
// 報告を待つのは、detach が戻った直後に unit が止まっても、移し終わっているようにするため。
func describeDetachScope(r *os.File, id string) string {
	_ = r.SetReadDeadline(time.Now().Add(detachReadyTimeout))
	line, err := bufio.NewReader(r).ReadString('\n')
	line = strings.TrimSpace(line)
	switch {
	case line == "ok":
		return "unit: " + detachScopeName(id) + " (stop with: " + detachStopCommand(id) + ")\n"
	case strings.HasPrefix(line, "failed: "):
		return "warning: not moved to a separate systemd scope; it stops if the bridge unit stops — " +
			strings.TrimPrefix(line, "failed: ") + "\n"
	case err != nil && !errors.Is(err, io.EOF):
		return "warning: could not confirm the move to a separate systemd scope: " + err.Error() + "\n"
	}
	return ""
}
