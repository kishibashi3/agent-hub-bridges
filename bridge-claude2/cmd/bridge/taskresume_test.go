package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const resumeTestPrompt = "合言葉を決めてください"

// resumeStep は mock の 1 回の query の結果。done なら完了マーカーを返す。
type resumeStep struct {
	usage queryUsage
	err   error
	done  bool
}

// scriptedRunner は steps を順に返す mockRunner を作る。
func scriptedRunner(t *testing.T, steps []resumeStep) *mockRunner {
	t.Helper()
	m := &mockRunner{}
	var taskUUID string
	m.queryFunc = func(_ context.Context, prompt, _ string, _ *activityTracker) (queryUsage, error) {
		if m.queryCalls > len(steps) {
			t.Fatalf("unexpected query #%d", m.queryCalls)
		}
		if id, ok := agenthub.ExtractCompletionUUID(prompt); ok {
			taskUUID = id
		}
		step := steps[m.queryCalls-1]
		if step.done {
			step.usage.CompletionMarkerUUID = taskUUID
		}
		return step.usage, step.err
	}
	return m
}

func setResumeEnv(t *testing.T, marker, resume string) {
	t.Helper()
	t.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", marker)
	t.Setenv(taskResumeEnv, resume)
	t.Setenv("PERSISTENT_MAX_TURNS", "3")
	t.Setenv("PERSISTENT_TIME_BUDGET_MINUTES", "60")
}

func runResumeTask(t *testing.T, m *mockRunner) error {
	t.Helper()
	msg := agenthub.Message{ID: "msg-1", Sender: "@peer"}
	return runPersistentTask(context.Background(), nil, m, msg, resumeTestPrompt, &config{},
		&activityTracker{}, newJournal(t.TempDir(), "test"))
}

func okStep(sessionID string) resumeStep {
	return resumeStep{usage: queryUsage{SessionID: sessionID, ResultReceived: true, AssistantReceived: true}}
}

func doneStep(sessionID string) resumeStep {
	s := okStep(sessionID)
	s.done = true
	return s
}

func assertResumeIDs(t *testing.T, m *mockRunner, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(m.resumeIDs, want) {
		t.Errorf("resume ids = %q, want %q", m.resumeIDs, want)
	}
}

// ターン 2 以降には直前のターンの session id が渡り、元のタスクは付かない。次のタスクは fresh。
func TestRunPersistentTask_ResumeWithinTaskOnly(t *testing.T) {
	setResumeEnv(t, "true", "true")

	first := scriptedRunner(t, []resumeStep{okStep("s1"), okStep("s2"), doneStep("s3")})
	if err := runResumeTask(t, first); err != nil {
		t.Fatal(err)
	}
	assertResumeIDs(t, first, "", "s1", "s2")
	if !strings.Contains(first.prompts[0], resumeTestPrompt) {
		t.Errorf("first prompt lacks the task: %q", first.prompts[0])
	}
	marker := first.prompts[0][strings.Index(first.prompts[0], taskCompletionMarker):][:len(taskCompletionMarker)+37]
	for i, p := range first.prompts[1:] {
		if strings.Contains(p, resumeTestPrompt) {
			t.Errorf("resumed prompt %d contains the initial prompt: %q", i+2, p)
		}
		if !strings.Contains(p, "作業を続けてください") || !strings.Contains(p, marker) {
			t.Errorf("resumed prompt %d lacks instruction or marker %q: %q", i+2, marker, p)
		}
	}

	second := scriptedRunner(t, []resumeStep{doneStep("s4")})
	if err := runResumeTask(t, second); err != nil {
		t.Fatal(err)
	}
	assertResumeIDs(t, second, "")
}

// assistant イベントの前の失敗は同じターンを fresh でやり直す。ターン数は消費しない。
func TestRunPersistentTask_ResumeFallback(t *testing.T) {
	setResumeEnv(t, "true", "true")
	m := scriptedRunner(t, []resumeStep{
		okStep("s1"),
		{usage: queryUsage{ResultReceived: true}, err: errors.New("claude result error (subtype=error_during_execution)")},
		okStep("f1"),
		doneStep("f1"), // PERSISTENT_MAX_TURNS=3 の 3 ターン目
	})
	if err := runResumeTask(t, m); err != nil {
		t.Fatal(err)
	}
	assertResumeIDs(t, m, "", "s1", "", "f1")
	if !strings.Contains(m.prompts[2], resumeTestPrompt) || !strings.Contains(m.prompts[2], "【継続ターン 2 / 3】") {
		t.Errorf("fallback prompt should be turn 2 with the task: %q", m.prompts[2])
	}
	if strings.Contains(m.prompts[3], resumeTestPrompt) {
		t.Errorf("turn after fallback should resume without the task: %q", m.prompts[3])
	}
}

func TestRunPersistentTask_ResumeNoFallback(t *testing.T) {
	queryErr := errors.New("boom")
	for _, tc := range []struct {
		name  string
		steps []resumeStep
		want  []string
	}{
		{
			name:  "failure after an assistant event",
			steps: []resumeStep{okStep("s1"), {usage: queryUsage{AssistantReceived: true}, err: queryErr}},
			want:  []string{"", "s1"},
		},
		{
			name:  "fresh query after fallback also fails",
			steps: []resumeStep{okStep("s1"), {err: queryErr}, {err: queryErr}},
			want:  []string{"", "s1", ""},
		},
		{
			name:  "first turn failure",
			steps: []resumeStep{{err: queryErr}},
			want:  []string{""},
		},
		{
			name: "subprocess timeout",
			steps: []resumeStep{okStep("s1"),
				{err: fmt.Errorf("claude subprocess killed: %w", errSubprocessTimeout)}},
			want: []string{"", "s1"},
		},
		{
			name:  "usage limit",
			steps: []resumeStep{okStep("s1"), {err: errors.New("You've hit your session limit · resets 3pm")}},
			want:  []string{"", "s1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setResumeEnv(t, "true", "true")
			m := scriptedRunner(t, tc.steps)
			if err := runResumeTask(t, m); err == nil {
				t.Fatal("want error")
			}
			assertResumeIDs(t, m, tc.want...)
		})
	}
}

// assistant イベントの前の失敗でも、停止 (ctx キャンセル) なら fallback しない。
// Done() が閉じる ctx はループ先頭の確認でも抜けるので、fallback の条件を見るために
// Err() だけが Canceled を返す stoppedCtx を使う。
func TestRunPersistentTask_ResumeNoFallbackOnCancel(t *testing.T) {
	setResumeEnv(t, "true", "true")
	m := scriptedRunner(t, []resumeStep{okStep("s1"), {err: errors.New("claude subprocess killed")}})
	msg := agenthub.Message{ID: "msg-1", Sender: "@peer"}
	err := runPersistentTask(stoppedCtx{context.Background()}, nil, m, msg, resumeTestPrompt, &config{},
		&activityTracker{}, newJournal(t.TempDir(), "test"))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	assertResumeIDs(t, m, "", "s1")
}

// 完了マーカーが無効なら、resume の flag が有効でも --resume は渡らず、prompt も変わらない。
func TestRunPersistentTask_ResumeWithoutMarker(t *testing.T) {
	var prompts []string
	for _, resume := range []string{"", "true"} {
		setResumeEnv(t, "", resume)
		m := scriptedRunner(t, []resumeStep{okStep("s1")})
		if err := runResumeTask(t, m); err != nil {
			t.Fatal(err)
		}
		assertResumeIDs(t, m, "")
		prompts = append(prompts, m.prompts[0])
	}
	if prompts[0] != prompts[1] {
		t.Errorf("prompt changed by resume flag:\n%q\n%q", prompts[0], prompts[1])
	}
}

// span に載る cost は resume したターンでは差分になり、fallback で基準値は消える。
func TestRunPersistentTask_ResumeSpanCost(t *testing.T) {
	setResumeEnv(t, "true", "true")
	t.Setenv("PERSISTENT_MAX_TURNS", "10")

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := globalTracer
	globalTracer = tp.Tracer("test")
	defer func() { globalTracer = prev }()

	costStep := func(sessionID string, total float64) resumeStep {
		s := okStep(sessionID)
		s.usage.TotalCostUSD = &total
		return s
	}
	failed := resumeStep{usage: queryUsage{}, err: errors.New("resume failed")}
	// fallback 後の fresh ターンが result を返さないと、基準値は上書きされない。
	// fallback で消していなければ、次のターンは失敗前の累計 (5) との差分になる。
	noResult := resumeStep{usage: queryUsage{SessionID: "f1", AssistantReceived: true}}
	last := costStep("f1", 7)
	last.done = true
	m := scriptedRunner(t, []resumeStep{costStep("s1", 2), costStep("s1", 5), failed, noResult, last})

	msg := agenthub.Message{ID: "550e8400-e29b-41d4-a716-446655440000", Sender: "@peer"}
	if err := runPersistentTask(context.Background(), nil, m, msg, resumeTestPrompt, &config{},
		&activityTracker{}, newJournal(t.TempDir(), "test")); err != nil {
		t.Fatal(err)
	}
	assertResumeIDs(t, m, "", "s1", "s1", "", "f1")

	var got []string
	for _, s := range rec.Ended() {
		cost := "-"
		for _, a := range s.Attributes() {
			if a.Key == "gen_ai.usage.cost_usd" {
				cost = a.Value.Emit()
			}
		}
		got = append(got, cost)
	}
	if want := []string{"2", "3", "-", "-", "-"}; !reflect.DeepEqual(got, want) {
		t.Errorf("span costs = %q, want %q", got, want)
	}
}

// flag が無効なら resume 引数は空で、継続プロンプトは元のタスクを含む現行の形のまま。
func TestRunPersistentTask_ResumeDisabled(t *testing.T) {
	setResumeEnv(t, "true", "")
	m := scriptedRunner(t, []resumeStep{okStep("s1"), doneStep("s1")})
	if err := runResumeTask(t, m); err != nil {
		t.Fatal(err)
	}
	assertResumeIDs(t, m, "", "")
	if !strings.Contains(m.prompts[1], "元のタスク:\n"+resumeTestPrompt) ||
		!strings.Contains(m.prompts[1], "前のターンで異なる UUID") {
		t.Errorf("continuation prompt changed with resume disabled: %q", m.prompts[1])
	}
}

// resume したターンの cost は累計の差分にする。
func TestTaskSessionObserveCost(t *testing.T) {
	usage := func(cost float64) queryUsage {
		return queryUsage{SessionID: "s", ResultReceived: true, TotalCostUSD: &cost}
	}
	var s taskSession
	for _, step := range []struct {
		resumeID string
		total    float64
		want     float64
	}{{"", 2, 2}, {"s", 5, 3}, {"s", 6, 1}} {
		got := s.observe(step.resumeID, usage(step.total))
		if got == nil || *got != step.want {
			t.Fatalf("observe(%q, %v) = %v, want %v", step.resumeID, step.total, got, step.want)
		}
	}
	if got := s.observe("s", usage(1)); got != nil {
		t.Errorf("non-cumulative value should be unknown, got %v", *got)
	}
	other := usage(10)
	other.SessionID = "other"
	if got := s.observe("s", other); got != nil {
		t.Errorf("cost of another session should be unknown, got %v", *got)
	}
	if got := (&taskSession{}).observe("s", usage(1)); got != nil {
		t.Errorf("unknown previous total should be unknown, got %v", *got)
	}
}

// claudeRunner は resume 引数を --resume にし、session id と assistant の有無を usage に載せる。
func TestClaudeRunnerResume(t *testing.T) {
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args.log")
	script := filepath.Join(dir, "fake-claude")
	body := "#!/bin/sh\nread -r _init\nread -r _msg\necho \"$@\" > '" + argsLog + "'\ncat <<'EOF'\n" +
		`{"type":"system","subtype":"init","session_id":"sess-init"}` + "\n" +
		`{"type":"assistant","session_id":"sess-init","message":{"role":"assistant","content":[]}}` + "\n" +
		okResultLine() + "\nEOF\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, runner, _, _ := newTestEnv(t, script)

	for _, resumeID := range []string{"", "prev-session", "-dash"} {
		usage, err := runner.query(context.Background(), "p", "sess", resumeID, &activityTracker{})
		if err != nil {
			t.Fatal(err)
		}
		if usage.SessionID != "sess-init" || !usage.AssistantReceived {
			t.Errorf("usage session=%q assistant=%v", usage.SessionID, usage.AssistantReceived)
		}
		data, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Fields(string(data))
		isResume := func(a string) bool { return strings.HasPrefix(a, "--resume") }
		if i := slices.IndexFunc(args, isResume); resumeID == "" && i >= 0 {
			t.Errorf("unexpected --resume: %v", args)
		} else if resumeID != "" && !slices.Contains(args, "--resume="+resumeID) {
			t.Errorf("want --resume=%s: %v", resumeID, args)
		}
	}
}
