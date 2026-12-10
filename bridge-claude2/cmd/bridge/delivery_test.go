package main

import (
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
	got := formatWakePrompt("@bridges-impl", msg, "@bridges-impl [x]", time.Date(2026, 12, 10, 15, 34, 0, 0, time.UTC))
	if strings.Contains(got, "SECRET-BODY-TEXT") {
		t.Fatalf("wake prompt must not carry the body:\n%s", got)
	}
	for _, want := range []string{
		msg.ID, "@planner", "get_thread", "get_messages", "message_ids", "all=true",
		"newly_marked", "caused_by", "@bridges-impl [x]", "送信時刻",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("wake prompt missing %q:\n%s", want, got)
		}
	}
}

func TestFormatWakePrompt_EdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 10, 15, 34, 0, 0, time.UTC)
	// timestamp が空: 送信時刻の行が消え、ほかは残る。
	got := formatWakePrompt("@w", agenthub.Message{ID: "id-1", Sender: "@a"}, "", now)
	if strings.Contains(got, "送信時刻") {
		t.Errorf("empty timestamp must drop the 送信時刻 line:\n%s", got)
	}
	if !strings.Contains(got, "id-1") || !strings.Contains(got, "@a") {
		t.Errorf("origin id / sender missing:\n%s", got)
	}
	// 送信者が空でも panic せず、ID は載る。
	got = formatWakePrompt("@w", agenthub.Message{ID: "id-2"}, "", now)
	if !strings.Contains(got, "id-2") {
		t.Errorf("origin id missing:\n%s", got)
	}
	// detach の案内が入っている。
	if !strings.Contains(got, detachGuidance) {
		t.Errorf("detachGuidance missing:\n%s", got)
	}
}

// 起動元の便は newly_marked を見ずに処理し、手順 4 は引いた便だけに当てる (review Minor 1)。
func TestFormatWakePrompt_OriginIgnoresNewlyMarked(t *testing.T) {
	got := formatWakePrompt("@w", agenthub.Message{ID: "id-3", Sender: "@a"}, "", time.Now())
	for _, want := range []string{"起動元の便は bridge が取ってある", "`newly_marked` は見ずに、必ず処理する", "処理する前に"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}
