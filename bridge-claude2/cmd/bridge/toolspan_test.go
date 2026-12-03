package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestSanitizeToolArg(t *testing.T) {
	tests := []struct{ name, key, value, want string }{
		{"path", "file_path", `"/tmp/a.go"`, "/tmp/a.go"},
		{"number", "limit", `20`, "20"},
		{"id array", "message_ids", `[ "a", "b" ]`, `["a","b"]`},
		{"message body", "message", `"hello"`, maskedValue},
		{"file content", "content", `"package main"`, maskedValue},
		{"prompt", "prompt", `"do it"`, maskedValue},
		{"edit text", "new_string", `"x"`, maskedValue},
		{"unknown key", "body", `"x"`, maskedValue},
		{"password key", "PASSWORD", `"x"`, maskedValue},
		{"compound key", "client_secret", `"x"`, maskedValue},
		{"plain command", "command", `"go test ./..."`, "go test ./..."},
		{"quoted word kept", "command", `"grep 'foo' a.go"`, "grep 'foo' a.go"},
		{"quoted text", "command", `"git commit -m \"private words here\""`, `git commit -m "…"`},
		{"heredoc", "command", `"cat > f <<EOF\nprivate words\nEOF"`, "cat > f …"},
		{"multiline", "command", `"ls\necho private"`, "ls…"},
		{"unterminated quote", "command", `"echo 'private words\nmore'"`, "echo '…"},
		{"bearer", "command", `"curl -H 'Authorization: Bearer abc' https://x"`, maskedValue},
		{"env assignment", "command", `"GH_PAT=abc gh pr list"`, maskedValue},
		{"known prefix", "command", `"echo ghp_abcdefghij0123456789"`, maskedValue},
		{"basic auth", "command", `"curl -u alice:hunter2 https://x"`, maskedValue},
		{"url userinfo", "url", `"https://alice:hunter2@example.com/a"`, maskedValue},
		{"url query", "url", `"https://example.com/a?sig=abc#f"`, "https://example.com/a"},
		{"secret after line 1", "command", `"ls\nexport API_KEY=abc"`, maskedValue},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeToolInput(json.RawMessage(`{"` + tt.key + `":` + tt.value + `}`))
			if got[tt.key] != tt.want {
				t.Errorf("got %q, want %q", got[tt.key], tt.want)
			}
		})
	}
}

func TestSanitizeToolArgTruncatesByRune(t *testing.T) {
	got := sanitizeToolInput(json.RawMessage(`{"path":"` + strings.Repeat("あ", 300) + `"}`))["path"]
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != toolArgMaxLen {
		t.Errorf("valid=%v runes=%d", utf8.ValidString(got), utf8.RuneCountInString(got))
	}
}

// stream-json から emit まで: root 1 + 完了した tool_use の数だけ child が出る。
func TestEmitSpanToolChildren(t *testing.T) {
	lines := []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls","description":"private words"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t2","name":"mcp__agent-hub__send_message","input":{"to":"@a","message":"private words"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","is_error":true}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t3","name":"Read","input":{}}]}}`,
		`{"type":"result","subtype":"success","is_error":false}`,
	}
	usage, err := readUntilResult(context.Background(),
		bufio.NewScanner(strings.NewReader(strings.Join(lines, "\n")+"\n")), io.Discard, nil, false)
	if err != nil {
		t.Fatal(err)
	}

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := globalTracer
	globalTracer = tp.Tracer("test")
	defer func() { globalTracer = prev }()

	const msgID = "550e8400-e29b-41d4-a716-446655440000"
	emitSpan(msgID, "", usage)

	spans := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range rec.Ended() {
		spans[s.Name()] = s
	}
	root := spans["bridge_claude2.send_message"]
	if len(rec.Ended()) != 3 || root == nil {
		t.Fatalf("spans = %v, want root + 2 children (t3 has no result)", spans)
	}
	for name, wantStatus := range map[string]codes.Code{
		"tool.Bash": codes.Ok, "tool.mcp__agent-hub__send_message": codes.Error,
	} {
		s := spans[name]
		if s == nil {
			t.Fatalf("missing span %s", name)
		}
		if s.Parent().SpanID() != root.SpanContext().SpanID() || s.SpanContext().TraceID() != root.SpanContext().TraceID() {
			t.Errorf("%s is not a child of root", name)
		}
		if s.Status().Code != wantStatus {
			t.Errorf("%s status = %v, want %v", name, s.Status().Code, wantStatus)
		}
		attrs := map[string]string{}
		for _, a := range s.Attributes() {
			attrs[string(a.Key)] = a.Value.Emit()
			if strings.Contains(a.Value.Emit(), "private") {
				t.Errorf("%s leaks %s", name, a.Key)
			}
		}
		if attrs["message.id"] != msgID || "tool."+attrs["tool.name"] != name {
			t.Errorf("%s attrs = %v", name, attrs)
		}
		if _, ok := attrs["duration_ms"]; !ok {
			t.Errorf("%s has no duration_ms", name)
		}
	}
}
