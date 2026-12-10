package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

func TestResolveDelivery(t *testing.T) {
	cases := []struct {
		name    string
		flagSet bool
		flagVal string
		env     string
		want    deliveryMode
		wantErr bool
	}{
		{"default is push", false, "push", "", deliveryPush, false},
		{"env pull", false, "push", "pull", deliveryPull, false},
		{"flag wins over env", true, "push", "pull", deliveryPush, false},
		{"flag pull", true, "pull", "", deliveryPull, false},
		{"bad flag", true, "bogus", "", "", true},
		{"bad env", false, "push", "bogus", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(deliveryEnv, c.env)
			got, err := resolveDelivery(c.flagSet, c.flagVal)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestFormatWakePrompt_NoBodyButOriginID(t *testing.T) {
	msg := agenthub.Message{
		ID:        "11111111-2222-3333-4444-555555555555",
		Sender:    "@planner",
		To:        "@bridges-impl",
		Body:      "SECRET-BODY-TEXT",
		Timestamp: "2026-12-10T15:32:56.400Z",
	}
	got := formatWakePrompt("@bridges-impl", msg, time.Date(2026, 12, 10, 15, 34, 0, 0, time.UTC))
	if strings.Contains(got, "SECRET-BODY-TEXT") {
		t.Fatalf("wake prompt must not carry the body:\n%s", got)
	}
	for _, want := range []string{
		msg.ID, "@planner", "get_thread", "get_messages", "message_ids", "all=true",
		"newly_marked", "caused_by", "送信時刻",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("wake prompt missing %q:\n%s", want, got)
		}
	}
}

func TestFormatWakePrompt_EdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 10, 15, 34, 0, 0, time.UTC)
	// timestamp が空: 送信時刻の行が消え、ほかは残る。
	got := formatWakePrompt("@w", agenthub.Message{ID: "id-1", Sender: "@a"}, now)
	if strings.Contains(got, "送信時刻") {
		t.Errorf("empty timestamp must drop the 送信時刻 line:\n%s", got)
	}
	if !strings.Contains(got, "id-1") || !strings.Contains(got, "@a") {
		t.Errorf("origin id / sender missing:\n%s", got)
	}
	// 送信者が空でも panic せず、ID は載る。
	got = formatWakePrompt("@w", agenthub.Message{ID: "id-2"}, now)
	if !strings.Contains(got, "id-2") {
		t.Errorf("origin id missing:\n%s", got)
	}
}

// 起動元の便は newly_marked を見ずに処理し、手順 4 は引いた便だけに当てる (review Minor 1)。
func TestFormatWakePrompt_OriginIgnoresNewlyMarked(t *testing.T) {
	got := formatWakePrompt("@w", agenthub.Message{ID: "id-3", Sender: "@a"}, time.Now())
	for _, want := range []string{"必ず対応する", "`newly_marked` の規則は当てない", "処理する前に"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}

// 受信の作法の改訂 (roles-kaz 7d3c40d): get_messages は limit 付き・has_more は next_cursor・truncated は get_thread。
func TestFormatWakePrompt_LimitAndTruncated(t *testing.T) {
	got := formatWakePrompt("@w", agenthub.Message{ID: "id-4", Sender: "@a"}, time.Now())
	for _, want := range []string{"`limit` 付き", "`has_more`", "`next_cursor`", "`truncated: true`", "`body_bytes`"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}

// pull では起こす前に起動元の便を既読にし (claim)、本文を載せずに起こす。既読は 1 回だけ。
func TestHandleMessage_Pull(t *testing.T) {
	var toolCalls []string
	srv := newMCPTestServer(t, &toolCalls)
	defer srv.Close()

	client := newTestClient(t, srv.URL)
	mock := newMockSession(false)
	cfg := newTestConfig(t, "")
	cfg.Delivery = deliveryPull
	mgr := newSessionManager(cfg, mock)

	msg := agenthub.Message{ID: "msg-pull", Sender: "@planner", To: "@testuser", Body: "SECRET-BODY-TEXT"}
	handleMessage(context.Background(), cfg, client, mgr, NewHealthState("single"), "@testuser", msg)

	if len(mock.injectList) != 1 {
		t.Fatalf("InjectMessage() called %d times, want 1", len(mock.injectList))
	}
	if strings.Contains(mock.injectList[0], "SECRET-BODY-TEXT") || !strings.Contains(mock.injectList[0], "msg-pull") {
		t.Errorf("pull prompt must carry the origin id but not the body:\n%s", mock.injectList[0])
	}
	marks := 0
	for _, name := range toolCalls {
		if name == "mark_as_read" {
			marks++
		}
	}
	if marks != 1 {
		t.Errorf("mark_as_read called %d times, want 1 (claim only); calls: %v", marks, toolCalls)
	}
}

// pull の claim: mark_as_read が newly_marked=false (席が先に既読にした) なら起こさない。
// エラー (応答だけ失われた場合を含む) は便を消さないよう、起こす側に倒す (review #567 Critical 1 / Minor 2)。
func TestHandleMessage_PullClaim(t *testing.T) {
	cases := []struct {
		name     string
		reply    string // "" なら server を閉じて claim をエラーにする
		wantWake int
	}{
		{"taken by the seat", `{"read":true,"newly_marked":false}`, 0},
		{"newly marked", `{"read":true,"newly_marked":true}`, 1},
		{"old hub", `ok`, 1},
		{"claim error", "", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req mcpRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("mcp-session-id", "s")
				if req.ID == nil {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				text, _ := json.Marshal(c.reply)
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":%s}]}}`, *req.ID, text)
			}))
			client := newTestClient(t, srv.URL)
			if c.reply == "" {
				srv.Close()
			} else {
				defer srv.Close()
			}
			mock := newMockSession(false)
			cfg := newTestConfig(t, "")
			cfg.Delivery = deliveryPull
			mgr := newSessionManager(cfg, mock)
			msg := agenthub.Message{ID: "msg-2", Sender: "@planner", To: "@testuser", Body: "B"}
			handleMessage(context.Background(), cfg, client, mgr, NewHealthState("single"), "@testuser", msg)
			if len(mock.injectList) != c.wantWake {
				t.Errorf("woke %d times, want %d", len(mock.injectList), c.wantWake)
			}
		})
	}
}
