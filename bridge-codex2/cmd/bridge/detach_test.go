package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

// TestMain は test binary が detach の見届け役 (detach-run) として起動されたときに
// サブコマンドを実行する (runDetach は os.Executable() = test binary を起動するため)。
func TestMain(m *testing.M) {
	if code, ok := bridge.RunSubcommand(os.Args[1:], bridge.DetachOptions{EngineName: "bridge-codex2"}); ok {
		os.Exit(code)
	}
	// テストから実ホストの systemd に scope を作らない (作るテストは自分で on にする)。
	os.Setenv(bridge.DetachScopeEnv, "off")
	os.Exit(m.Run())
}

// setDetachEnv は codex から detach を呼んだときと同じ env を立てる。
func setDetachEnv(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "detached")
	t.Setenv(bridge.DetachDirEnv, dir)
	t.Setenv(bridge.DetachSessionEnv, "@requester")
	t.Setenv(bridge.DetachCausedByEnv, "orig-msg-1")
	return dir
}

// startDetach は detach で command を流し、開始の記録を返す。
func startDetach(t *testing.T, dir string, args ...string) bridge.DetachRecord {
	t.Helper()
	var out, errOut strings.Builder
	if code := runDetach(args, &out, &errOut); code != 0 {
		t.Fatalf("runDetach code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "detached: id=") {
		t.Fatalf("runDetach stdout = %q", out.String())
	}
	entries, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	var recs []string
	for _, e := range entries {
		if !strings.HasSuffix(e, ".done.json") {
			recs = append(recs, e)
		}
	}
	if len(recs) != 1 {
		t.Fatalf("records = %v, want 1", recs)
	}
	var rec bridge.DetachRecord
	if err := readTestJSON(recs[0], &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// waitDone は終了の記録が書かれるまで待って返す。
func waitDone(t *testing.T, dir string, rec bridge.DetachRecord) bridge.DetachResult {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var res bridge.DetachResult
		if err := readTestJSON(filepath.Join(dir, rec.ID+".done.json"), &res); err == nil {
			return res
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("detached command did not finish in time")
	return bridge.DetachResult{}
}

// runDetach は `detach` サブコマンドを test binary 自身 (TestMain が RunSubcommand を呼ぶ) で
// 実行する。SDK の runDetach は公開していないため、本物の経路 (サブコマンド) を通す。
func runDetach(args []string, stdout, stderr io.Writer) int {
	cmd := exec.Command(os.Args[0], append([]string{"detach"}, args...)...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		return 1
	}
	return 0
}

func readTestJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func detachFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func writeJSONFile(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
