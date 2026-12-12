package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestReadAgyTurnFromCapturedRoundTrip(t *testing.T) {
	fixture, err := os.Open("testdata/agy-1.5.30.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer fixture.Close()
	turn, err := readAgyTurn(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if turn.SessionID == "" || turn.Response != "AGY_M2_ROUNDTRIP\n" ||
		!turn.UsageKnown || turn.InputTokens != 17841 || turn.OutputTokens != 873 ||
		turn.CacheReadInputTokens != 26289 || turn.IsError {
		t.Fatalf("unexpected result: %+v", turn)
	}
	if len(turn.ToolUses) != 1 || turn.ToolUses[0].Name != "call_mcp_tool" ||
		turn.ToolUses[0].End.Before(turn.ToolUses[0].Start) ||
		turn.ToolUses[0].Start.Equal(time.Time{}) {
		t.Fatalf("unexpected tool uses: %+v", turn.ToolUses)
	}
	if len(turn.Replies) != 1 || turn.Replies[0].CausedBy != "0581e169-a1e4-4d68-8799-4035a08e84c2" {
		t.Fatalf("unexpected replies: %+v", turn.Replies)
	}
}

func TestReadAgyTurnRejectsMissingOrFailedResult(t *testing.T) {
	for _, stream := range []string{
		`{"event":"init","conversation_id":"session"}`,
		`{"event":"result","result":{"status":"ERROR"}}`,
	} {
		if _, err := readAgyTurn(strings.NewReader(stream)); err == nil {
			t.Fatalf("accepted incomplete or failed stream: %s", stream)
		}
	}
}
