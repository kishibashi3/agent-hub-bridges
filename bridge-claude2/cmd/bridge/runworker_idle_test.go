package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// idleRun は runWorker を回し、自力で戻ったか・戻るまでの時間・ログを返す。
func idleRun(t *testing.T, hub *mockHub, url string, idle time.Duration, poll string, run time.Duration, prompts string, during func()) (bool, time.Duration, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv(inboxPollIntervalEnv, poll)
	dir := t.TempDir()
	t.Setenv("AGENT_HUB_CURSOR_FILE", filepath.Join(dir, "cursor"))
	cfg := &config{
		Participant: "limit-test", DisplayName: "limit-test", AgentHubURL: url, GitHubPAT: "x",
		Workdir: dir, ClaudeCLI: writeRecordingFakeClaude(t, dir, prompts, okResultLine(), 0),
		Mode: "stateful", JournalDir: t.TempDir(), SubprocessTimeout: 5 * time.Second,
		ScannerBufferSize: 1 << 20, ReconnectBackoff: 200 * time.Millisecond,
		IdleTimeout: idle, DetachDir: t.TempDir(),
	}
	var b bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	defer slog.SetDefault(prev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	done := make(chan struct{})
	go func() { runWorker(ctx, cfg, ""); close(done) }()
	if during != nil {
		go during()
	}
	self := false
	select {
	case <-done:
		self = true
	case <-time.After(run):
	}
	el := time.Since(start)
	cancel()
	<-done
	l := b.String()
	t.Logf("idle=%v poll=%ss self=%v elapsed=%v idleReached=%d reconnecting=%d listening=%d", idle, poll, self, el.Round(10*time.Millisecond),
		strings.Count(l, "idle timeout reached"), strings.Count(l, "runWorker: reconnecting"), strings.Count(l, "registered and listening"))
	return self, el, l
}

// A + B: poll が走っていても idle 経過後に自力で終わる。
func TestRunWorker_IdleExitsWhilePolling(t *testing.T) {
	hub := newMockHub(t)
	self, _, _ := idleRun(t, hub, hub.srv.URL, 2*time.Second, "0.5", 9*time.Second, "/dev/null", nil)
	if !self {
		t.Fatal("runWorker did not exit by itself")
	}
}

// B のみ: poll が idle より長い。
func TestRunWorker_IdleExitsPollLonger(t *testing.T) {
	hub := newMockHub(t)
	self, _, _ := idleRun(t, hub, hub.srv.URL, 1*time.Second, "60", 9*time.Second, "/dev/null", nil)
	if !self {
		t.Fatal("runWorker did not exit by itself")
	}
}

// 便が届くと idle の起点が戻る (1.5s 時点の便 → 3s より後に終わる)。
func TestRunWorker_IdleResetByMessage(t *testing.T) {
	hub := newMockHub(t)
	prompts := filepath.Join(t.TempDir(), "p.log")
	self, el, _ := idleRun(t, hub, hub.srv.URL, 2*time.Second, "0.2", 10*time.Second, prompts, func() {
		time.Sleep(1500 * time.Millisecond)
		hub.setInbox(`[{"id":"m1","from":"@peer","to":"@limit-test","message":"hello-body","timestamp":"2026-11-30T09:00:01.000Z"}]`)
	})
	data, _ := os.ReadFile(prompts)
	if !strings.Contains(string(data), "hello-body") {
		t.Fatalf("message not processed: %s", data)
	}
	if !self || el < 3300*time.Millisecond {
		t.Fatalf("self=%v elapsed=%v; want self exit after >=3.3s", self, el)
	}
}

// 接続エラーで session が切れたときは、終わらずに reconnect する。
func TestRunWorker_ErrorStillReconnects(t *testing.T) {
	hub := newMockHub(t)
	var fail atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		hub.srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	_, _, l := idleRun(t, hub, proxy.URL, 4*time.Second, "0.3", 3500*time.Millisecond, "/dev/null", func() {
		time.Sleep(800 * time.Millisecond)
		fail.Store(true)
		time.Sleep(700 * time.Millisecond)
		fail.Store(false)
	})
	if !strings.Contains(l, "runWorker: reconnecting") || strings.Count(l, "registered and listening") < 2 {
		t.Fatalf("did not reconnect; log:\n%s", l)
	}
}

// 0 は無効。
func TestRunWorker_IdleZeroDisabled(t *testing.T) {
	hub := newMockHub(t)
	self, _, _ := idleRun(t, hub, hub.srv.URL, 0, "0.3", 2*time.Second, "/dev/null", nil)
	if self {
		t.Fatal("exited although disabled")
	}
}

// limit 休眠明け (deferred が空) でも idle の起点を戻す。戻さないと、休眠中に発火済みの
// timer で起きた直後に終了する (#485 の head 1f71018 の退行)。
func TestRunHubSession_LimitWakeResetsIdle(t *testing.T) {
	hub := newMockHub(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv(inboxPollIntervalEnv, "60")
	dir := t.TempDir()
	t.Setenv("AGENT_HUB_CURSOR_FILE", filepath.Join(dir, "cursor"))
	cfg := &config{
		Participant: "limit-test", DisplayName: "limit-test", AgentHubURL: hub.srv.URL, GitHubPAT: "x",
		Workdir: dir, ClaudeCLI: writeRecordingFakeClaude(t, dir, "/dev/null", okResultLine(), 0),
		Mode: "stateful", JournalDir: t.TempDir(), SubprocessTimeout: 5 * time.Second,
		ScannerBufferSize: 1 << 20, ReconnectBackoff: 200 * time.Millisecond,
		IdleTimeout: 2 * time.Second, DetachDir: t.TempDir(),
	}
	sl := &limitSleeper{store: newDeferredStore(cfg.JournalDir, cfg.stateKey())}
	until := time.Now().Add(3 * time.Second)
	sl.enter(&limitReachedError{Kind: "session", Until: until}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	_, _, err := runHubSession(ctx, cfg, "", newClaudeRunner(cfg, ""), cursorPos{}, &activityTracker{},
		&messageGapTracker{}, newJournal(cfg.JournalDir, cfg.stateKey()), sl)
	sinceWake := time.Since(until)
	t.Logf("err=%v sinceWake=%v", err, sinceWake.Round(10*time.Millisecond))
	if !errors.Is(err, errIdleTimeout) {
		t.Fatalf("err=%v, want errIdleTimeout", err)
	}
	if sinceWake < 1500*time.Millisecond {
		t.Fatalf("exited %v after wake; want about 2s (idle timer was not reset)", sinceWake)
	}
}
