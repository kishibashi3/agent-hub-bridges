package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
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

	for _, resumeID := range []string{"", "prev-session"} {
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
		if i := slices.Index(args, "--resume"); resumeID == "" && i >= 0 {
			t.Errorf("unexpected --resume: %v", args)
		} else if resumeID != "" && (i < 0 || i+1 >= len(args) || args[i+1] != resumeID) {
			t.Errorf("want --resume %s: %v", resumeID, args)
		}
	}
}
