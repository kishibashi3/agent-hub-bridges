package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

// 起こした便の ID (wake 文面の「起動元の便: ID `x`」) を logPath に追記する fake codex。
func writeWakeRecordingFakeCodex(t *testing.T, dir, logPath string) string {
	t.Helper()
	path := filepath.Join(dir, "fake-codex-wake")
	script := "#!/bin/sh\ngrep -o 'ID `[a-z0-9]*`' | head -n 1 | tr -d '`' | sed 's/^ID /body /' >> '" + logPath + "'\n" +
		"echo '{\"type\":\"turn.completed\"}'\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// pull で 1 通目の起動中に席が 2 通目を既読にした (mark_as_read が newly_marked=false) とき、
// 2 通目は起こさない。startup catchup / polling loop / graceful drain の 3 経路 (review #567 Critical 1)。
func TestRunHubSession_PullSkipsMessageTakenBySeat(t *testing.T) {
	const ts = "2026-09-16T09:00:01.000Z"
	m1Only := inboxJSON(t, msgAt("m1", ts))
	cases := []struct {
		name        string
		inbox       func(batch string) []string
		cancelAfter int
	}{
		{"startup catchup", func(b string) []string { return []string{b} }, 2},
		{"polling loop", func(b string) []string { return []string{"[]", b} }, 2},
		{"graceful drain", func(b string) []string { return []string{"[]", m1Only, b} }, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(bridge.CursorFileEnv, filepath.Join(dir, "cursor.json"))
			t.Setenv(bridge.JournalDirEnv, filepath.Join(dir, "journals"))
			logPath := filepath.Join(dir, "dispatched.log")

			batch := inboxJSON(t, msgAt("m1", ts), msgAt("m2", ts), msgAt("m3", ts))
			hub := newMockHub(t, tc.inbox(batch)...)
			hub.markReply = map[string]string{"m2": `{"read":true,"newly_marked":false}`}
			cfg := &config{
				User:              "codex-test",
				AgentHubURL:       hub.srv.URL,
				GitHubPAT:         "ghp_test",
				Mode:              "stateful",
				Workdir:           dir,
				CodexCLI:          writeWakeRecordingFakeCodex(t, dir, logPath),
				CodexHomeDir:      dir,
				PollInterval:      time.Hour,
				SubprocessTimeout: 10 * time.Second,
				ScannerBufferSize: 64 * 1024,
				Delivery:          bridge.DeliveryPull,
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _, _ = runHubSession(ctx, cfg, newCodexRunner(cfg), bridge.CursorPos{},
					&activityTracker{}, &messageGapTracker{}, bridge.NewJournal(bridge.StateKey(cfg.Tenant, cfg.User)))
			}()
			deadline := time.Now().Add(5 * time.Second)
			for len(readDispatched(t, logPath)) < tc.cancelAfter && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Fatal("runHubSession did not return after ctx cancel")
			}

			want := []string{"m1", "m3"}
			if got := readDispatched(t, logPath); !reflect.DeepEqual(got, want) {
				t.Errorf("woken = %v, want %v (m2 was taken by the seat)", got, want)
			}
		})
	}
}

// push では newly_marked を見ず、従来どおり常に起こす。
func TestClaimForWake_PushIgnoresNewlyMarked(t *testing.T) {
	hub := newMockHub(t)
	hub.markReply = map[string]string{"m1": `{"read":true,"newly_marked":false}`}
	cfg := &config{User: "codex-test"}
	client, err := agenthub.New(hub.srv.URL, "ghp_test", cfg.User, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg.Delivery = bridge.DeliveryPush
	if !bridge.ClaimForWake(context.Background(), client, cfg.Delivery == bridge.DeliveryPull, msgAt("m1", ""), "test") {
		t.Error("push must wake regardless of newly_marked")
	}
	cfg.Delivery = bridge.DeliveryPull
	if bridge.ClaimForWake(context.Background(), client, cfg.Delivery == bridge.DeliveryPull, msgAt("m1", ""), "test") {
		t.Error("pull must not wake when newly_marked=false")
	}
	hub.srv.Close()
	if !bridge.ClaimForWake(context.Background(), client, cfg.Delivery == bridge.DeliveryPull, msgAt("m2", ""), "test") {
		t.Error("pull claim error must wake (do not drop the message)")
	}
}
