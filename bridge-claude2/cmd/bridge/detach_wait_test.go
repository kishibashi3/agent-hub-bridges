package main

import (
	"bytes"
	"context"
	"errors"
	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// spool に走行中 (見届け役 = このテストのプロセス) の記録を置く。
func putRunningRecord(t *testing.T, dir, id, session, causedBy, cwd string, argv []string) detachRecord {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	start, _ := readStartTime(os.Getpid())
	rec := detachRecord{ID: id, Argv: argv, Cwd: cwd, Session: session, CausedBy: causedBy,
		StartedAt: time.Now().UTC().Format(time.RFC3339Nano), LogPath: filepath.Join(dir, id+".log"),
		SupervisorPID: os.Getpid(), SupervisorStart: start}
	if err := writeJSONFile(detachRecordPath(dir, id), rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func finishRecord(t *testing.T, dir, id string, code int) {
	t.Helper()
	if err := writeJSONFile(filepath.Join(dir, id+".done.json"),
		detachResult{ExitCode: code, EndedAt: time.Now().UTC().Format(time.RFC3339Nano)}); err != nil {
		t.Error(err) // goroutine から呼ばれるので Fatal は使えない
	}
}

// (c) 同じ席・同じ cwd・同じコマンドの detach は重ねて起動しない。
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
	t.Setenv(detachCausedByEnv, "msg-2")
	second := run()
	if !strings.Contains(second, "already running") {
		t.Fatalf("second detach should join the running one:\n%s", second)
	}
	var n int
	for _, x := range scanUnnotifiedDetaches(dir, time.Now()) {
		n++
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
	// 別の依頼主・別のコマンドは別の処理
	t.Setenv(detachSessionEnv, "@other")
	var out, errOut bytes.Buffer
	if code := runDetach([]string{"--", cmd}, &out, &errOut); code != 0 || strings.Contains(out.String(), "already running") {
		t.Fatalf("another session must start its own: %s", out.String())
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitAllDetachesDone(t, dir) // TempDir の後始末と見届け役の書き込みが競合しないように (#556)
}

// (a)(b) 待つ間は claude を呼ばず、終わったら結果を渡す。
func TestSettleDetaches_WaitsThenHandsOverResult(t *testing.T) {
	dir := t.TempDir()
	detachWaitPoll = 20 * time.Millisecond
	t.Cleanup(func() { detachWaitPoll = 2 * time.Second })
	putRunningRecord(t, dir, "d1", "@planner", "msg-1", "/w", []string{"cargo test"})
	putRunningRecord(t, dir, "other", "@planner", "msg-OTHER", "/w", []string{"x"})
	go func() {
		time.Sleep(150 * time.Millisecond)
		finishRecord(t, dir, "d1", 0)
	}()
	start := time.Now()
	got, waited := settleDetaches(context.Background(), dir, "@planner", "msg-1", time.Hour)
	if len(got) != 1 || got[0].Record.ID != "d1" {
		t.Fatalf("want d1 handed over, got %+v", got)
	}
	if waited < 100*time.Millisecond || time.Since(start) > 3*time.Second {
		t.Errorf("waited = %v", waited)
	}
	if !detachFileExists(filepath.Join(dir, "d1.notified")) {
		t.Error("claimed result must be marked notified so the regular notice does not repeat it")
	}
	if detachFileExists(filepath.Join(dir, "other.notified")) {
		t.Error("another request's detach must be left alone")
	}
	if p := detachResultsPrompt(got, dir, time.Now()); !strings.Contains(p, "d1") || !strings.Contains(p, "exit code 0") {
		t.Errorf("prompt lacks result: %s", p)
	}
}

func TestSettleDetaches_CtxCancelDoesNotClaim(t *testing.T) {
	dir := t.TempDir()
	detachWaitPoll = 20 * time.Millisecond
	t.Cleanup(func() { detachWaitPoll = 2 * time.Second })
	putRunningRecord(t, dir, "d1", "@planner", "msg-1", "/w", []string{"x"})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	got, _ := settleDetaches(ctx, dir, "@planner", "msg-1", time.Hour)
	if len(got) != 0 || detachFileExists(filepath.Join(dir, "d1.notified")) {
		t.Fatalf("nothing should be claimed on cancel: %+v", got)
	}
}

func TestSettleDetaches_NoDetach_ReturnsImmediately(t *testing.T) {
	got, waited := settleDetaches(context.Background(), t.TempDir(), "@planner", "msg-1", time.Hour)
	if got != nil || waited > time.Second {
		t.Fatalf("got=%v waited=%v", got, waited)
	}
}

// (d) 再開時: 走行中は結び直して示し、終了済みは結果を渡し、別の依頼主のものには触らない。
func TestAdoptDetaches_ShowsRunningAndFinished(t *testing.T) {
	dir := t.TempDir()
	putRunningRecord(t, dir, "run1", "@planner", "old-msg", "/w", []string{"cargo check"})
	putRunningRecord(t, dir, "fin1", "@planner", "old-msg", "/w", []string{"cargo test"})
	finishRecord(t, dir, "fin1", 101)
	putRunningRecord(t, dir, "oth1", "@someone", "x", "/w", []string{"y"})

	claimed, text := adoptDetaches(dir, "@planner", "new-msg", time.Now())
	if len(claimed) != 1 || claimed[0].Record.ID != "fin1" {
		t.Fatalf("claimed = %+v", claimed)
	}
	for _, want := range []string{"run1", "cargo check", "走行中", "fin1", "exit code 101"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "oth1") {
		t.Error("another session's detach must not be adopted")
	}
	// 走行中は新しいタスクに結び直されている (終了の結果がそのタスクに届く)
	var rec detachRecord
	if err := readJSONFile(detachRecordPath(dir, "run1"), &rec); err != nil || rec.CausedBy != "new-msg" {
		t.Errorf("run1 should be re-pointed: %+v %v", rec, err)
	}
	if !detachFileExists(filepath.Join(dir, "fin1.notified")) {
		t.Error("finished result should be claimed")
	}
	if _, text := adoptDetaches("", "@planner", "m", time.Now()); text != "" {
		t.Error("no detach dir = no text")
	}
}

// (a)(b) 永続タスクのループ: detach を待つ間はターンを使わず、終わったら結果が次のターンに載る。
func TestRunPersistentTask_WaitsForDetachWithoutSpendingTurns(t *testing.T) {
	t.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", "true")
	t.Setenv("PERSISTENT_MAX_TURNS", "3")
	t.Setenv("PERSISTENT_TIME_BUDGET_MINUTES", "60")
	detachWaitPoll = 20 * time.Millisecond
	t.Cleanup(func() { detachWaitPoll = 2 * time.Second })

	spool := filepath.Join(t.TempDir(), "detached")
	msg := agenthubMsg("msg-1", "@planner")
	var taskUUID string
	mock := &mockRunner{}
	mock.queryFunc = func(ctx context.Context, prompt, sessionID string, tracker *activityTracker) (queryUsage, error) {
		switch mock.queryCalls {
		case 1:
			taskUUID, _ = agenthubExtractUUID(prompt)
			putRunningRecord(t, spool, "d1", "@planner", "msg-1", "/w", []string{"cargo test"})
			go func() { time.Sleep(300 * time.Millisecond); finishRecord(t, spool, "d1", 0) }()
			return queryUsage{}, nil // マーカーなしでターンを終える = detach の結果待ち
		default:
			if !strings.Contains(prompt, "d1") || !strings.Contains(prompt, "exit code 0") {
				t.Errorf("turn %d prompt lacks the detach result:\n%s", mock.queryCalls, prompt)
			}
			return queryUsage{CompletionMarkerUUID: taskUUID}, nil
		}
	}
	cfg := &config{DetachDir: spool}
	if err := runPersistentTask(context.Background(), nil, mock, msg, "task", cfg, &activityTracker{}, newJournal(t.TempDir(), "test")); err != nil {
		t.Fatalf("runPersistentTask: %v", err)
	}
	if mock.queryCalls != 2 {
		t.Fatalf("want 2 turns (no turns spent while waiting), got %d", mock.queryCalls)
	}
}

// (d) 打ち切り後の新しいタスクの最初の prompt に、未回収の detach が載る。
func TestRunPersistentTask_ResumeShowsUnclaimedDetach(t *testing.T) {
	t.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", "true")
	t.Setenv("PERSISTENT_MAX_TURNS", "2")
	spool := filepath.Join(t.TempDir(), "detached")
	putRunningRecord(t, spool, "old1", "@planner", "old-msg", "/w", []string{"cargo check"})
	var taskUUID string
	mock := &mockRunner{}
	mock.queryFunc = func(ctx context.Context, prompt, sessionID string, tracker *activityTracker) (queryUsage, error) {
		taskUUID, _ = agenthubExtractUUID(prompt)
		if !strings.Contains(prompt, "old1") || !strings.Contains(prompt, "cargo check") {
			t.Errorf("first prompt should show the unclaimed detach:\n%s", prompt)
		}
		return queryUsage{CompletionMarkerUUID: taskUUID}, nil
	}
	cfg := &config{DetachDir: spool}
	if err := runPersistentTask(context.Background(), nil, mock, agenthubMsg("new-msg", "@planner"), "task", cfg, &activityTracker{}, newJournal(t.TempDir(), "test")); err != nil {
		t.Fatalf("runPersistentTask: %v", err)
	}
}

func agenthubMsg(id, sender string) agenthub.Message { return agenthub.Message{ID: id, Sender: sender} }

func agenthubExtractUUID(prompt string) (string, bool) { return agenthub.ExtractCompletionUUID(prompt) }

// 累計の上限が 0 なら待たず、走行中のものは claim しない (#547 review 修正 2)。
func TestSettleDetaches_NoBudgetDoesNotWait(t *testing.T) {
	dir := t.TempDir()
	putRunningRecord(t, dir, "d1", "@planner", "msg-1", "/w", []string{"sleep 99"})
	start := time.Now()
	got, _ := settleDetaches(context.Background(), dir, "@planner", "msg-1", 0)
	if len(got) != 0 || time.Since(start) > time.Second {
		t.Fatalf("must not wait or claim a running detach: got=%+v", got)
	}
}

// 結果を載せたターンの query がエラーで終わったら、claim の印を外して通常の便で出し直す (#547 review 修正 1)。
func TestRunPersistentTask_QueryErrorReleasesClaimedResult(t *testing.T) {
	spool := filepath.Join(t.TempDir(), "detached")
	putRunningRecord(t, spool, "d1", "@planner", "msg-OLD", "/w", []string{"cargo test"})
	finishRecord(t, spool, "d1", 0)
	mock := &mockRunner{}
	mock.queryFunc = func(ctx context.Context, prompt, sessionID string, tracker *activityTracker) (queryUsage, error) {
		return queryUsage{}, errors.New("boom")
	}
	t.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", "true")
	cfg := &config{DetachDir: spool}
	_ = runPersistentTask(context.Background(), nil, mock, agenthubMsg("msg-1", "@planner"), "task", cfg, &activityTracker{}, newJournal(t.TempDir(), "test"))
	if _, err := os.Stat(filepath.Join(spool, "d1.notified")); err == nil {
		t.Fatal("claimed result must be released when the turn that carried it fails")
	}
}

// #547 (b): 2 本以上待つとき、1 本目が終わった時点でその結果を返す (2 本目の終了を待たない)。
func TestSettleDetaches_ReturnsFirstFinishedWithoutWaitingForRest(t *testing.T) {
	dir := t.TempDir()
	detachWaitPoll = 20 * time.Millisecond
	t.Cleanup(func() { detachWaitPoll = 2 * time.Second })
	putRunningRecord(t, dir, "d1", "@planner", "msg-1", "/w", []string{"a"})
	putRunningRecord(t, dir, "d2", "@planner", "msg-1", "/w", []string{"b"})
	go func() {
		time.Sleep(100 * time.Millisecond)
		finishRecord(t, dir, "d1", 0)
	}()
	start := time.Now()
	got, _ := settleDetaches(context.Background(), dir, "@planner", "msg-1", time.Hour)
	if len(got) != 1 || got[0].Record.ID != "d1" {
		t.Fatalf("want only d1 handed over, got %+v", got)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("returned too late: %v", time.Since(start))
	}
	if detachFileExists(filepath.Join(dir, "d2.notified")) {
		t.Error("running d2 must not be claimed")
	}
	// 残りは次の呼び出しで待つ
	go func() {
		time.Sleep(100 * time.Millisecond)
		finishRecord(t, dir, "d2", 0)
	}()
	got, _ = settleDetaches(context.Background(), dir, "@planner", "msg-1", time.Hour)
	if len(got) != 1 || got[0].Record.ID != "d2" {
		t.Fatalf("want d2 on the next call, got %+v", got)
	}
}
