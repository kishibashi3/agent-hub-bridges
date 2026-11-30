package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

const (
	replyNew     = `{"read":true,"newly_marked":true}`
	replyTaken   = `{"read":true,"newly_marked":false}`
	replyOldHub  = `{"read":true}`
	markAllEvent = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"mcp__agent-hub__mark_as_read","input":{"all":true}}]}}`
)

func claimMsg(id, ts string) agenthub.Message {
	return agenthub.Message{ID: id, Sender: "@peer", To: "@limit-test", Body: "body-" + id, Timestamp: ts}
}

func runClaimBatch(t *testing.T, output string, replies map[string]string, markedRead map[string]bool) (string, *mockHub) {
	t.Helper()
	t.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", "false")
	dir := t.TempDir()
	logPath := filepath.Join(dir, "dispatched.log")
	script := writeRecordingFakeClaude(t, dir, logPath, output, 0)
	client, cfg, runner, hub, journal := newTestEnv(t, script)
	hub.markReply = replies
	msgs := []agenthub.Message{claimMsg("m1", "2026-11-30T09:00:01.000Z"), claimMsg("m2", "2026-11-30T09:00:02.000Z")}
	processMessages(context.Background(), cfg, client, runner, nil, cursorPos{},
		&activityTracker{}, &messageGapTracker{}, journal, &limitSleeper{}, msgs, markedRead, "test")
	data, _ := os.ReadFile(logPath)
	return string(data), hub
}

func TestProcessMessages_Claim(t *testing.T) {
	cases := []struct {
		name       string
		output     string
		replies    map[string]string
		markedRead map[string]bool
		wantM1     bool
		wantM2     bool
	}{
		{"taken by another bridge", okResultLine(), map[string]string{"m1": replyTaken, "m2": replyNew}, nil, false, true},
		{"both newly marked", okResultLine(), map[string]string{"m1": replyNew, "m2": replyNew}, nil, true, true},
		{"old hub", okResultLine(), map[string]string{"m1": replyOldHub, "m2": replyOldHub}, nil, true, true},
		{"marked by us before limit sleep", okResultLine(), map[string]string{"m1": replyTaken, "m2": replyTaken}, map[string]bool{"m1": true}, true, false},
		{"inner session marked all", markAllEvent + "\n" + okResultLine(), map[string]string{"m1": replyNew, "m2": replyTaken}, nil, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, hub := runClaimBatch(t, c.output, c.replies, c.markedRead)
			if has := strings.Contains(got, "body-m1"); has != c.wantM1 {
				t.Errorf("m1 dispatched = %v, want %v", has, c.wantM1)
			}
			if has := strings.Contains(got, "body-m2"); has != c.wantM2 {
				t.Errorf("m2 dispatched = %v, want %v", has, c.wantM2)
			}
			if !c.wantM1 && len(hub.callsNamed("send_message")) != 0 {
				t.Error("skipped message must not produce a reply")
			}
		})
	}
}

// mark_as_read がエラーなら、主が分からないので従来どおり渡す。
func TestClaimMessage_ErrorDispatches(t *testing.T) {
	client, _, runner, hub, _ := newTestEnv(t, "unused")
	hub.srv.Close()
	if !claimMessage(context.Background(), client, &runner.claims, claimMsg("m1", ""), false, "test") {
		t.Error("claim error must dispatch")
	}
}

func TestRunGracefulDrain_SkipsClaimedByAnother(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "dispatched.log")
	script := writeRecordingFakeClaude(t, dir, logPath, okResultLine(), 0)
	client, cfg, runner, hub, journal := newTestEnv(t, script)
	hub.markReply = map[string]string{"m1": replyTaken, "m2": replyNew}
	hub.setInbox(`[{"id":"m1","from":"@peer","to":"@limit-test","message":"body-m1","timestamp":"2026-11-30T09:00:01.000Z"},` +
		`{"id":"m2","from":"@peer","to":"@limit-test","message":"body-m2","timestamp":"2026-11-30T09:00:02.000Z"}]`)
	runGracefulDrain(client, runner, cfg, cursorPos{}, &activityTracker{}, journal, "@limit-test", &limitSleeper{})
	data, _ := os.ReadFile(logPath)
	if strings.Contains(string(data), "body-m1") || !strings.Contains(string(data), "body-m2") {
		t.Errorf("drain dispatched wrong messages: %q", data)
	}
}

func TestIsMarkAllAsRead(t *testing.T) {
	cases := []struct {
		name, raw string
		want      bool
	}{
		{markAsReadToolName, `{"all":true}`, true},
		{"mcp__plugin_agent-hub-plugin_agent-hub__mark_as_read", `{"all":true}`, true},
		{markAsReadToolName, `{"all":false}`, false},
		{markAsReadToolName, `{"message_id":"m1"}`, false},
		{sendMessageToolName, `{"all":true}`, false},
		{markAsReadToolName, ``, false},
	}
	for _, c := range cases {
		if got := isMarkAllAsRead(c.name, []byte(c.raw)); got != c.want {
			t.Errorf("isMarkAllAsRead(%q, %q) = %v, want %v", c.name, c.raw, got, c.want)
		}
	}
}
