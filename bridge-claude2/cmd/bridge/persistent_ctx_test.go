package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

// 通常の依頼 (handleOne) で起動した claude に、detach が要る env が全部渡ること (issue #395)。
// handleOne が runPersistentTask を呼ぶようになってから SESSION / CAUSED_BY が抜け、detach が起動できなかった。
func TestHandleOne_PassesDetachEnv(t *testing.T) {
	for _, marker := range []string{"false", "true"} {
		t.Run("marker="+marker, func(t *testing.T) {
			t.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", marker)
			t.Setenv("PERSISTENT_MAX_TURNS", "1")
			// テスト自体が bridge 配下で動いていても、親環境の値で通らないようにする
			t.Setenv(detachSessionEnv, "")
			t.Setenv(detachCausedByEnv, "")
			dir := t.TempDir()
			envLog := filepath.Join(dir, "env.log")
			script := filepath.Join(dir, "fake-claude-env")
			body := "#!/bin/sh\nread -r _init\nread -r _msg\nenv > '" + envLog + "'\ncat <<'EOF'\n" + okResultLine() + "\nEOF\n"
			if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			client, cfg, runner, _, journal := newTestEnv(t, script)
			cfg.DetachDir = filepath.Join(dir, "detached")

			// marker=true は 1 ターンで予算切れになりエラーを返すが、ここで見るのは env だけ
			_ = handleOne(context.Background(), client, runner, inbound("hello"), cfg, &activityTracker{}, journal)

			data, err := os.ReadFile(envLog)
			if err != nil {
				t.Fatal(err)
			}
			got := "\n" + string(data)
			for _, want := range []string{
				detachSessionEnv + "=@peer",
				detachCausedByEnv + "=msg-1",
				detachDirEnv + "=" + cfg.DetachDir,
			} {
				if !strings.Contains(got, "\n"+want+"\n") {
					t.Errorf("claude env missing %q", want)
				}
			}
		})
	}
}

// 完了マーカー無効 (既定) なら Stop フックの差し戻し (issue #393) が効く。有効なら途中ターンを
// 差し戻さないよう載せない。
func TestRunPersistentTask_ReplyCheck(t *testing.T) {
	for _, tc := range []struct {
		marker string
		want   bool
	}{{"false", true}, {"true", false}} {
		t.Run("marker="+tc.marker, func(t *testing.T) {
			t.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", tc.marker)
			var rc *replyCheck
			mock := &mockRunner{queryFunc: func(ctx context.Context, prompt, _ string, _ *activityTracker) (queryUsage, error) {
				rc = newReplyCheck(ctx)
				id, _ := agenthub.ExtractCompletionUUID(prompt)
				return queryUsage{CompletionMarkerUUID: id}, nil
			}}
			msg := agenthub.Message{ID: "m-393", Sender: "@planner"}
			if err := runPersistentTask(context.Background(), nil, mock, msg, "task", &config{}, &activityTracker{}, newJournal(t.TempDir(), "test")); err != nil {
				t.Fatal(err)
			}
			if rc == nil || rc.enabled != tc.want {
				t.Fatalf("reply check = %+v, want enabled=%v", rc, tc.want)
			}
			if tc.want && (rc.target.MsgID != msg.ID || rc.target.Sender != msg.Sender) {
				t.Errorf("target = %+v", rc.target)
			}
		})
	}
}
