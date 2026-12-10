package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// #551 項目 1: 見届け役を起動できなかった記録 (pid なし) は走行中とみなさず、再試行を止めない。
func TestFindRunningDuplicate_IgnoresRecordWithoutSupervisor(t *testing.T) {
	dir := t.TempDir()
	rec := detachRecord{ID: "d0", Argv: []string{"x"}, Cwd: "/w", Session: "@planner",
		StartedAt: time.Now().UTC().Format(time.RFC3339Nano), LogPath: filepath.Join(dir, "d0.log")}
	if err := writeJSONFile(detachRecordPath(dir, "d0"), rec); err != nil {
		t.Fatal(err)
	}
	if dup := findRunningDuplicate(dir, "@planner", "/w", []string{"x"}, time.Now()); dup != nil {
		t.Fatalf("a record without supervisor pid must not be a duplicate: %+v", dup)
	}
}

// #551 項目 4: 引き継いだ detach は、新しいタスクの待ちの対象にならない。
func TestSettleDetaches_DoesNotWaitForAdopted(t *testing.T) {
	dir := t.TempDir()
	detachWaitPoll = 20 * time.Millisecond
	t.Cleanup(func() { detachWaitPoll = 2 * time.Second })
	putRunningRecord(t, dir, "old", "@planner", "msg-OLD", "/w", []string{"long"})
	if claimed, text := adoptDetaches(dir, "@planner", "msg-NEW", time.Now()); len(claimed) != 0 || !strings.Contains(text, "old") {
		t.Fatalf("adopt: claimed=%v text=%q", claimed, text)
	}
	start := time.Now()
	got, _ := settleDetaches(context.Background(), dir, "@planner", "msg-NEW", time.Hour)
	if len(got) != 0 || time.Since(start) > time.Second {
		t.Fatalf("must not wait for an adopted detach: got=%v after %v", got, time.Since(start))
	}
	// 終わったら、このタスクに結果が渡る
	finishRecord(t, dir, "old", 0)
	got, _ = settleDetaches(context.Background(), dir, "@planner", "msg-NEW", time.Hour)
	if len(got) != 1 || got[0].Record.ID != "old" {
		t.Fatalf("finished adopted detach should be handed over: %v", got)
	}
}

// #551 項目 5: spool の dir が無い席の adopt は、何も出さず何も作らずに戻る。
func TestAdoptDetaches_NoSpoolDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	if claimed, text := adoptDetaches(dir, "@planner", "m", time.Now()); claimed != nil || text != "" {
		t.Fatalf("want nothing, got %v %q", claimed, text)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("adopt must not create the spool dir: %v", err)
	}
}

// #551 項目 3: detach はロックを残さない (戻った後に別の取得が通る)。
func TestRunDetach_ReleasesLock(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(detachDirEnv, dir)
	t.Setenv(detachSessionEnv, "@planner")
	var out, errOut bytes.Buffer
	if code := runDetach([]string{"--", "true"}, &out, &errOut); code != 0 {
		t.Fatalf("runDetach = %d: %s", code, errOut.String())
	}
	done := make(chan struct{})
	go func() {
		unlock, err := lockDetachDir(dir)
		if err == nil {
			unlock()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("lock still held after runDetach returned")
	}
}
