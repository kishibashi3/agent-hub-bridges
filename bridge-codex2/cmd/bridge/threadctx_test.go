package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

// fakeThreadFetcher は get_thread の応答テキストを ParseThread に通して返す (SDK の GetThread と同じ経路)。
type fakeThreadFetcher struct {
	text  string // get_thread のテキスト結果
	err   error  // RPC 自体の失敗
	calls int
	limit int
}

func (f *fakeThreadFetcher) GetThread(_ context.Context, _ string, limit int) (*agenthub.Thread, error) {
	f.calls++
	f.limit = limit
	if f.err != nil {
		return nil, f.err
	}
	return agenthub.ParseThread(f.text)
}

func threadJSON(t *testing.T, msgs ...agenthub.Message) string {
	t.Helper()
	type wireMsg struct {
		ID        string  `json:"id"`
		From      string  `json:"from"`
		To        string  `json:"to"`
		Message   string  `json:"message"`
		CausedBy  *string `json:"caused_by"`
		Timestamp string  `json:"timestamp"`
	}
	wire := make([]wireMsg, 0, len(msgs))
	for _, m := range msgs {
		w := wireMsg{ID: m.ID, From: m.Sender, To: m.To, Message: m.Body, Timestamp: m.Timestamp}
		if m.CausedBy != "" {
			cb := m.CausedBy
			w.CausedBy = &cb
		}
		wire = append(wire, w)
	}
	b, err := json.Marshal(map[string]any{"root_id": msgs[0].ID, "thread_size": len(msgs), "messages": wire})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func chainMsg(id, causedBy, body string) agenthub.Message {
	return agenthub.Message{ID: id, Sender: "@ope", To: "@me", Body: body, CausedBy: causedBy,
		Timestamp: "2026-11-24T00:00:00.000Z"}
}

var defaultTestThreadCfg = bridge.ThreadContextConfig{MaxMessages: 10, MaxChars: 8000}

// TestFormatPromptThreadContext: 添える文字列は本文の指示のあと・footer の前に入り、空なら何も足さない。
func TestFormatPromptThreadContext(t *testing.T) {
	msg := chainMsg("c", "b", "BODY-C")
	footer := "@me [bridge] (operator-supervised)"
	got := formatPrompt("@me", msg, footer, "【同じ鎖の前の便 TEST】", time.Unix(0, 0))
	ib, it, iff := strings.Index(got, "BODY-C"), strings.Index(got, "【同じ鎖の前の便 TEST】"), strings.Index(got, footer)
	if ib < 0 || it < 0 || iff < 0 || !(ib < it && it < iff) {
		t.Fatalf("order body < thread ctx < footer not kept: %q", got)
	}
	if formatPrompt("@me", msg, footer, "", time.Unix(0, 0)) != strings.Replace(got, "\n\n【同じ鎖の前の便 TEST】", "", 1) {
		t.Error("empty thread ctx must leave the stage-1 prompt unchanged")
	}
}
