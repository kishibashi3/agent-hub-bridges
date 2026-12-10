package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// #549: 同じ依頼主・同じ cwd・同じコマンドの detach は重ねて起動しない。
func TestDetach_DuplicateRunning_NotStartedAgain(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(detachDirEnv, dir)
	t.Setenv(detachSessionEnv, "@planner")
	t.Setenv(detachCausedByEnv, "msg-1")
	gate := filepath.Join(dir, "gate")
	cmd := "while [ ! -e '" + gate + "' ]; do sleep 0.05; done"
	run := func() string {
		var out, errOut bytes.Buffer
		if code := runDetach([]string{"--", cmd}, &out, &errOut); code != 0 {
			t.Fatalf("runDetach = %d: %s", code, errOut.String())
		}
		return out.String()
	}
	first := run()
	if strings.Contains(first, "already running") {
		t.Fatalf("first detach must start: %s", first)
	}
	t.Setenv(detachCausedByEnv, "msg-2")
	second := run()
	if !strings.Contains(second, "already running") {
		t.Fatalf("second detach should join the running one:\n%s", second)
	}
	var n int
	for _, x := range scanUnnotifiedDetaches(dir, time.Now()) {
		n++
		if !x.Running {
			t.Errorf("want running, got %+v", x)
		}
		if x.Record.CausedBy != "msg-2" {
			t.Errorf("result should be re-pointed to the latest request, caused_by=%q", x.Record.CausedBy)
		}
		if !strings.Contains(first, x.Record.ID) || !strings.Contains(second, x.Record.ID) {
			t.Errorf("both outputs should show the same id %s", x.Record.ID)
		}
	}
	if n != 1 {
		t.Fatalf("want 1 detach-run, got %d", n)
	}
	if got := pendingDetachNotices(dir, time.Now()); len(got) != 0 {
		t.Errorf("a running detach must not produce a notice: %+v", got)
	}
	// 別の依頼主は別の処理
	t.Setenv(detachSessionEnv, "@other")
	var out, errOut bytes.Buffer
	if code := runDetach([]string{"--", cmd}, &out, &errOut); code != 0 || strings.Contains(out.String(), "already running") {
		t.Fatalf("another session must start its own: %s", out.String())
	}
	// 空白だけ違うコマンドも別の処理 (正規化しない)
	t.Setenv(detachSessionEnv, "@planner")
	out.Reset()
	if code := runDetach([]string{"--", cmd + " "}, &out, &errOut); code != 0 || strings.Contains(out.String(), "already running") {
		t.Fatalf("a differently spelled command must start its own: %s", out.String())
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
}

// 終わった処理には合流せず、新しく起動する。
func TestDetach_FinishedIsNotJoined(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(detachDirEnv, dir)
	t.Setenv(detachSessionEnv, "@planner")
	t.Setenv(detachCausedByEnv, "msg-1")
	for i := 0; i < 2; i++ {
		var out, errOut bytes.Buffer
		if code := runDetach([]string{"--", "true"}, &out, &errOut); code != 0 {
			t.Fatalf("runDetach = %d: %s", code, errOut.String())
		}
		if strings.Contains(out.String(), "already running") {
			t.Fatalf("run %d joined a finished one: %s", i, out.String())
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			ns := scanUnnotifiedDetaches(dir, time.Now())
			if len(ns) > 0 && !ns[len(ns)-1].Running {
				break
			}
		}
		for _, n := range pendingDetachNotices(dir, time.Now()) {
			_ = markDetachNotified(dir, n.Record.ID)
		}
	}
}
