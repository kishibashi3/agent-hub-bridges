package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge/otel"
)

// codex CLI 0.172.0 の実出力の形 (長い欄は省略)。
const sampleTurn = `{"type":"thread.started","thread_id":"t1"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"secret body"}}
{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"/bin/bash -lc 'cat a.txt'","status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"/bin/bash -lc 'cat a.txt'","exit_code":0,"status":"completed"}}
{"type":"item.started","item":{"id":"item_2","type":"command_execution","command":"/bin/bash -lc false","status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_2","type":"command_execution","command":"/bin/bash -lc false","exit_code":1,"status":"failed"}}
{"type":"item.started","item":{"id":"item_3","type":"file_change","changes":[{"path":"/w/b.txt","kind":"add"},{"path":"/w/c.txt","kind":"update"}],"status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_3","type":"file_change","changes":[{"path":"/w/b.txt","kind":"add"},{"path":"/w/c.txt","kind":"update"}],"status":"completed"}}
{"type":"item.started","item":{"id":"item_4","type":"mcp_tool_call","server":"agent-hub","tool":"send_message","arguments":{"to":"@x","message":"hi there"},"status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_4","type":"mcp_tool_call","server":"agent-hub","tool":"send_message","arguments":{"to":"@x","message":"hi there"},"status":"completed"}}
{"type":"item.started","item":{"id":"item_5","type":"web_search","id":"exec-1","query":""}}
{"type":"item.completed","item":{"id":"item_5","type":"web_search","id":"exec-1","query":"private words"}}
{"type":"item.started","item":{"id":"item_6","type":"command_execution","command":"/bin/bash -lc 'sleep 100'","status":"in_progress"}}
{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":800,"cache_write_input_tokens":0,"output_tokens":50,"reasoning_output_tokens":0}}
`

func TestReadOutputToolsAndUsage(t *testing.T) {
	r := &codexRunner{cfg: &config{ContextStage: bridge.ContextStageNone}}
	u := r.readOutput(context.Background(), strings.NewReader(sampleTurn), nil)
	r.applyTurnUsage(&u, false)
	if !u.UsageKnown || u.InputTokens != 200 || u.CacheReadInputTokens != 800 || u.OutputTokens != 50 {
		t.Fatalf("usage = %+v", u)
	}

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := turnObserver
	turnObserver = otel.NewWithTracerProvider(tp, codexOtelConfig("@test", ""))
	defer func() { turnObserver = prev }()
	const id = "d4a8211b-dcae-4fac-a5cf-3fd154104dc9"
	emitSpan(id, u)

	spans := rec.Ended()
	root := spans[len(spans)-1]
	if root.Name() != "bridge_codex2.send_message" {
		t.Fatalf("root = %s", root.Name())
	}
	want := []map[string]string{
		{"tool.name": "command_execution", "tool.args.command": "cat a.txt"},
		{"tool.name": "command_execution", "tool.args.command": "false"},
		{"tool.name": "file_change", "tool.args.path": "/w/b.txt,/w/c.txt", "tool.args.type": "add,update"},
		{"tool.name": "mcp__agent-hub__send_message", "tool.args.to": "@x", "tool.args.message": maskedValue},
		{"tool.name": "web_search", "tool.args.query": maskedValue},
	}
	// 終わっていないコマンド (item_6) は出さない
	if len(spans) != len(want)+1 {
		t.Fatalf("spans = %d, want %d", len(spans), len(want)+1)
	}
	for i, w := range want {
		s := spans[i]
		if s.Parent().SpanID() != root.SpanContext().SpanID() || s.Name() != "tool."+w["tool.name"] {
			t.Errorf("span %d: name=%s parent=%s", i, s.Name(), s.Parent().SpanID())
		}
		got := attrMap(s.Attributes())
		if got["message.id"] != id {
			t.Errorf("span %d: message.id=%q", i, got["message.id"])
		}
		if _, ok := got["duration_ms"]; !ok {
			t.Errorf("span %d: no duration_ms", i)
		}
		for k, v := range w {
			if got[k] != v {
				t.Errorf("span %d: %s=%q, want %q", i, k, got[k], v)
			}
		}
	}
	if spans[1].Status().Description == "" {
		t.Error("failed command must have error status")
	}

	// 値が分からない便は usage 属性を付けない
	emitSpan(id, queryUsage{})
	spans = rec.Ended()
	if _, ok := attrMap(spans[len(spans)-1].Attributes())["gen_ai.usage.input_tokens"]; ok {
		t.Error("unknown usage must not be reported")
	}
}

func attrMap(kv []attribute.KeyValue) map[string]string {
	m := map[string]string{}
	for _, a := range kv {
		m[string(a.Key)] = a.Value.Emit()
	}
	return m
}

func TestUnwrapShellCommand(t *testing.T) {
	for in, want := range map[string]string{
		"/bin/bash -lc 'cat a.txt'": "cat a.txt",
		"/bin/bash -lc false":       "false",
		// codex 0.172.0 の実出力 (引用の連結)
		`/bin/bash -lc "echo \"it's a test\" "'$HOME'`: `echo "it's a test" $HOME`,
		"git status":            "git status",
		"/bin/bash -lc 'broken": "/bin/bash -lc 'broken",
	} {
		if got := unwrapShellCommand(in); got != want {
			t.Errorf("unwrap(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCommandSanitized(t *testing.T) {
	for in, want := range map[string]string{
		`/bin/bash -lc 'git commit -m "private words"'`:       `git commit -m "…"`,
		`/bin/bash -lc 'curl -H "Authorization: Bearer x" u'`: maskedValue,
		"/bin/bash -lc 'cat <<EOF\nprivate\nEOF'":             "cat …",
	} {
		it := &codexItem{Type: "command_execution", Command: in}
		if got := toolItemArgs(it)["command"]; got != want {
			t.Errorf("command(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestApplyTurnUsageResume(t *testing.T) {
	dir := t.TempDir()
	cfg := &config{ContextStage: bridge.ContextStageLast, CodexHomeDir: dir}
	turn := func(thread string, in, cached, out int, resumed bool) queryUsage {
		// 毎回新しい runner (= bridge 再起動をまたいでも引ける)
		r := &codexRunner{cfg: cfg}
		u := queryUsage{ThreadID: thread, threadTotal: &codexUsage{InputTokens: in, CachedInputTokens: cached, OutputTokens: out}}
		r.applyTurnUsage(&u, resumed)
		return u
	}
	if u := turn("t1", 1000, 800, 50, false); !u.UsageKnown || u.InputTokens != 200 {
		t.Fatalf("first = %+v", u)
	}
	u := turn("t1", 1500, 1200, 70, true)
	if !u.UsageKnown || u.InputTokens != 100 || u.CacheReadInputTokens != 400 || u.OutputTokens != 20 {
		t.Fatalf("resumed = %+v", u)
	}
	// 前回の累計が無い resume は不明。次の便からは引ける
	if u := turn("t2", 9000, 0, 90, true); u.UsageKnown {
		t.Fatalf("unknown baseline = %+v", u)
	}
	if u := turn("t2", 9100, 0, 95, true); !u.UsageKnown || u.InputTokens != 100 || u.OutputTokens != 5 {
		t.Fatalf("after unknown = %+v", u)
	}
	// 壊れた保存 file は無視する
	if err := os.WriteFile(filepath.Join(dir, threadUsageFile), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if u := turn("t1", 2000, 1600, 90, true); u.UsageKnown {
		t.Fatalf("broken file = %+v", u)
	}
}
