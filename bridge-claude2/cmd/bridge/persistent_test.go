package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

func TestEnableCompletionMarker(t *testing.T) {
	tests := []struct {
		name    string
		envVal  string
		want    bool
		setEnv  bool
	}{
		{
			name:   "not set (default: disabled)",
			setEnv: false,
			want:   false,
		},
		{
			name:   "set to true",
			envVal: "true",
			setEnv: true,
			want:   true,
		},
		{
			name:   "set to false",
			envVal: "false",
			setEnv: true,
			want:   false,
		},
		{
			name:   "set to empty",
			envVal: "",
			setEnv: true,
			want:   false,
		},
		{
			name:   "set to invalid value",
			envVal: "yes",
			setEnv: true,
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 環境変数をクリーンアップ
			old := os.Getenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER")
			defer func() {
				if old != "" {
					os.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", old)
				} else {
					os.Unsetenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER")
				}
			}()

			if tt.setEnv {
				os.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", tt.envVal)
			} else {
				os.Unsetenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER")
			}

			got := enableCompletionMarker()
			if got != tt.want {
				t.Errorf("enableCompletionMarker() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGenerateTaskUUID(t *testing.T) {
	uuid1 := generateTaskUUID()
	uuid2 := generateTaskUUID()

	if uuid1 == "" {
		t.Fatal("generateTaskUUID returned empty string")
	}
	if uuid2 == "" {
		t.Fatal("generateTaskUUID returned empty string")
	}
	if uuid1 == uuid2 {
		t.Fatal("generateTaskUUID returned same UUID twice")
	}
	if !validateUUIDv4(uuid1) {
		t.Fatalf("generateTaskUUID returned invalid UUID v4: %s", uuid1)
	}
	if !validateUUIDv4(uuid2) {
		t.Fatalf("generateTaskUUID returned invalid UUID v4: %s", uuid2)
	}
}

func TestValidateUUIDv4(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{
			name:  "valid UUID v4",
			input: "550e8400-e29b-41d4-a716-446655440000",
			want:  true,
		},
		{
			name:  "valid UUID v4 with different variant",
			input: "123e4567-e89b-42d3-a456-426614174000",
			want:  true,
		},
		{
			name:  "invalid - UUID v1",
			input: "550e8400-e29b-11d4-a716-446655440000",
			want:  false,
		},
		{
			name:  "invalid - wrong version digit",
			input: "550e8400-e29b-31d4-a716-446655440000",
			want:  false,
		},
		{
			name:  "invalid - wrong variant digit",
			input: "550e8400-e29b-41d4-1716-446655440000",
			want:  false,
		},
		{
			name:  "invalid - garbage",
			input: "garbage",
			want:  false,
		},
		{
			name:  "invalid - empty",
			input: "",
			want:  false,
		},
		{
			name:  "invalid - no hyphens",
			input: "550e8400e29b41d4a716446655440000",
			want:  false,
		},
		{
			name:  "valid - uppercase (SDK 仕様: case-insensitive)",
			input: "550E8400-E29B-41D4-A716-446655440000",
			want:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validateUUIDv4(tt.input)
			if got != tt.want {
				t.Errorf("validateUUIDv4(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestExtractCompletionUUID(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "valid marker (SDK 仕様: TASK_COMPLETION_UUID:)",
			output: "TASK_COMPLETION_UUID: 550e8400-e29b-41d4-a716-446655440000",
			want:   "550e8400-e29b-41d4-a716-446655440000",
		},
		{
			name:   "valid marker with text before and after",
			output: "Some text before TASK_COMPLETION_UUID: 550e8400-e29b-41d4-a716-446655440000 and after",
			want:   "550e8400-e29b-41d4-a716-446655440000",
		},
		{
			name:   "valid marker in JSON",
			output: `{"type":"assistant","message":{"content":"TASK_COMPLETION_UUID: 550e8400-e29b-41d4-a716-446655440000"}}`,
			want:   "550e8400-e29b-41d4-a716-446655440000",
		},
		{
			name:   "valid marker with extra whitespace",
			output: "TASK_COMPLETION_UUID:   550e8400-e29b-41d4-a716-446655440000",
			want:   "550e8400-e29b-41d4-a716-446655440000",
		},
		{
			name:   "valid marker - case insensitive (uppercase)",
			output: "TASK_COMPLETION_UUID: 550E8400-E29B-41D4-A716-446655440000",
			want:   "550e8400-e29b-41d4-a716-446655440000",
		},
		{
			name:   "valid marker - case insensitive (mixed case marker)",
			output: "task_completion_uuid: 550e8400-e29b-41d4-a716-446655440000",
			want:   "550e8400-e29b-41d4-a716-446655440000",
		},
		{
			name:   "invalid - garbage UUID",
			output: "TASK_COMPLETION_UUID: garbage",
			want:   "",
		},
		{
			name:   "invalid - no UUID",
			output: "TASK_COMPLETION_UUID:",
			want:   "",
		},
		{
			name:   "invalid - no marker",
			output: "Some text without marker",
			want:   "",
		},
		{
			name:   "invalid - wrong version",
			output: "TASK_COMPLETION_UUID: 550e8400-e29b-31d4-a716-446655440000",
			want:   "",
		},
		{
			name:   "invalid - wrong variant",
			output: "TASK_COMPLETION_UUID: 550e8400-e29b-41d4-1716-446655440000",
			want:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractCompletionUUID(tt.output)
			if got != tt.want {
				t.Errorf("extractCompletionUUID(%q) = %q, want %q", tt.output, got, tt.want)
			}
		})
	}
}

// mockRunner は runPersistentTask のテスト用モック runner。
type mockRunner struct {
	// queryFunc は query メソッドの動作をカスタマイズする関数。
	queryFunc func(ctx context.Context, prompt, sessionID string, tracker *activityTracker) (queryUsage, error)
	// queryCalls は query が呼ばれた回数。
	queryCalls int
}

func (m *mockRunner) query(ctx context.Context, prompt, sessionID string, tracker *activityTracker) (queryUsage, error) {
	m.queryCalls++
	if m.queryFunc != nil {
		return m.queryFunc(ctx, prompt, sessionID, tracker)
	}
	return queryUsage{}, nil
}

// TestRunPersistentTask_ContinuationPromptContainsInitial は、
// 継続プロンプトに元のタスク内容（initialPrompt）が含まれることを確認する。
// (issue #252 Phase 2 テスト結果: UUID mismatch 後の再出力を可能にするための回帰テスト)
func TestRunPersistentTask_ContinuationPromptContainsInitial(t *testing.T) {
	tests := []struct {
		name           string
		markerEnabled  bool
		maxTurns       int
		expectedTurns  int // 実際に実行されるターン数
	}{
		{
			name:          "with completion marker enabled",
			markerEnabled: true,
			maxTurns:      3,
			expectedTurns: 3,
		},
		{
			name:          "with completion marker disabled",
			markerEnabled: false,
			maxTurns:      3,
			expectedTurns: 1, // マーカー無効時は1ターンで終了
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 環境変数を設定
			old := os.Getenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER")
			defer func() {
				if old != "" {
					os.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", old)
				} else {
					os.Unsetenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER")
				}
			}()
			if tt.markerEnabled {
				os.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", "true")
			} else {
				os.Unsetenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER")
			}

			// persistentMaxTurns を一時的に変更
			oldMaxTurns := persistentMaxTurns
			persistentMaxTurns = tt.maxTurns
			defer func() { persistentMaxTurns = oldMaxTurns }()

			// persistentTimeBudget を短く設定
			oldTimeBudget := persistentTimeBudget
			persistentTimeBudget = 1 * time.Hour // 十分長く設定してタイムアウトしないようにする
			defer func() { persistentTimeBudget = oldTimeBudget }()

			ctx := context.Background()
			initialPrompt := "Test initial task prompt"

			// 一時ディレクトリを作成
			tmpDir := t.TempDir()
			journal := newJournal(tmpDir, "test")

			// query が呼ばれた際のプロンプトを記録
			// 最後のターンで完了マーカーを返してエスカレーションを防ぐ
			var prompts []string
			var taskUUID string
			mock := &mockRunner{
				queryFunc: func(ctx context.Context, prompt, sessionID string, tracker *activityTracker) (queryUsage, error) {
					prompts = append(prompts, prompt)
					// 初回ターンで UUID を抽出
					if taskUUID == "" && tt.markerEnabled {
						// prompt から UUID を抽出（TASK_COMPLETION_UUID: <uuid> の形式）
						taskUUID = extractCompletionUUID(prompt)
					}
					// 最後のターンで完了マーカーを返す
					if len(prompts) == tt.maxTurns {
						return queryUsage{CompletionMarkerUUID: taskUUID}, nil
					}
					return queryUsage{}, nil
				},
			}

			// runPersistentTask を呼び出し
			// (client は nil なので完了通知送信時にパニックする)
			msg := agenthub.Message{ID: "test-msg", Sender: "test-sender"}

			// パニックをキャッチ（client=nil による完了通知送信の失敗を無視）
			func() {
				defer func() {
					if r := recover(); r != nil {
						// パニックを無視（client=nil による SendMessage の失敗）
					}
				}()
				_ = runPersistentTask(ctx, nil, mock, msg, initialPrompt, &config{}, &activityTracker{}, journal)
			}()

			// 検証: 呼ばれた回数が期待通りか
			if len(prompts) != tt.expectedTurns {
				t.Fatalf("expected %d prompts, got %d", tt.expectedTurns, len(prompts))
			}

			// 検証: 2ターン目以降のプロンプトに initialPrompt が含まれているか
			for i := 1; i < len(prompts); i++ {
				if !containsString(prompts[i], initialPrompt) {
					t.Errorf("continuation prompt at turn %d does not contain initial prompt\n"+
						"initial: %q\n"+
						"prompt: %q",
						i+1, initialPrompt, prompts[i])
				}
			}

			// 検証: 継続プロンプトの形式が期待通りか
			for i := 1; i < len(prompts); i++ {
				expectedPrefix := fmt.Sprintf("【継続ターン %d / %d】", i+1, tt.maxTurns)
				if !containsString(prompts[i], expectedPrefix) {
					t.Errorf("continuation prompt at turn %d does not contain expected prefix %q\n"+
						"prompt: %q",
						i+1, expectedPrefix, prompts[i])
				}
			}
		})
	}
}

// TestRunPersistentTask_DisabledMarkerStillRuns は、
// 完了マーカー機能が無効の場合、runPersistentTask が1ターンで終了することを確認する。
// (issue #252 Phase 2 テスト結果: flag 無効時は元の runPrompt と同じ動作 = 1ターンで終了)
func TestRunPersistentTask_DisabledMarkerStillRuns(t *testing.T) {
	// 環境変数を無効に設定
	old := os.Getenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER")
	defer func() {
		if old != "" {
			os.Setenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER", old)
		} else {
			os.Unsetenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER")
		}
	}()
	os.Unsetenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER")

	// persistentMaxTurns を一時的に変更
	maxTurns := 5
	oldMaxTurns := persistentMaxTurns
	persistentMaxTurns = maxTurns
	defer func() { persistentMaxTurns = oldMaxTurns }()

	// persistentTimeBudget を短く設定
	oldTimeBudget := persistentTimeBudget
	persistentTimeBudget = 1 * time.Hour
	defer func() { persistentTimeBudget = oldTimeBudget }()

	ctx := context.Background()
	initialPrompt := "Test task for disabled marker"

	// 一時ディレクトリを作成
	tmpDir := t.TempDir()
	journal := newJournal(tmpDir, "test")

	var queryCalls int
	mock := &mockRunner{
		queryFunc: func(ctx context.Context, prompt, sessionID string, tracker *activityTracker) (queryUsage, error) {
			queryCalls++
			return queryUsage{}, nil
		},
	}

	msg := agenthub.Message{ID: "test-msg", Sender: "test-sender"}

	// runPersistentTask は client=nil のためエスカレーション時にパニックする
	// パニックをキャッチして、query が呼ばれた回数を確認する
	func() {
		defer func() {
			if r := recover(); r != nil {
				// パニックを無視（エスカレーション時の nil client によるもの）
			}
		}()
		_ = runPersistentTask(ctx, nil, mock, msg, initialPrompt, &config{}, &activityTracker{}, journal)
	}()

	// 検証: マーカー無効時は1ターンで終了する
	expectedCalls := 1
	if queryCalls != expectedCalls {
		t.Errorf("expected %d query calls (single turn), got %d", expectedCalls, queryCalls)
	}
}

// containsString は s に substr が含まれているか確認する。
func containsString(s, substr string) bool {
	return len(substr) > 0 && len(s) >= len(substr) &&
		(s == substr || len(s) > len(substr) && contains(s, substr))
}

func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// TestCleanInitialPrompt は cleanInitialPrompt が既存の完了マーカー指示を除去することを確認する。
// Phase 2 テスト issue: UUID mismatch 後の再出力失敗 — 上流メッセージに含まれる UUID 指示との混在を防ぐ。
func TestCleanInitialPrompt(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		want     string
		mustNot  []string // これらの文字列が結果に含まれていてはいけない
	}{
		{
			name: "removes persistent task block with UUID",
			input: `あなたは agent-hub の peer worker @test として動いています。
元のタスク: カウントダウンを実行してください。

【永続化タスク (issue #252)】この作業は完了まで継続します。作業が終わったら、必ず以下のマーカーを出力してください:
TASK_COMPLETION_UUID: f2e9c526-bce7-4420-ab50-a292ec996bc3
このマーカーが出力されるまで、bridge は次のターンでプロンプトを送り続けます。

【GitHub 投稿ルール】
footer を付けること。`,
			want: `あなたは agent-hub の peer worker @test として動いています。
元のタスク: カウントダウンを実行してください.

【GitHub 投稿ルール】
footer を付けること.
`,
			mustNot: []string{"永続化タスク", "TASK_COMPLETION_UUID", "f2e9c526-bce7-4420-ab50-a292ec996bc3"},
		},
		{
			name: "removes standalone UUID line",
			input: `元のタスク内容です。
TASK_COMPLETION_UUID: 12345678-1234-4000-8000-123456789abc
その他の内容です。`,
			want: `元のタスク内容です.
その他の内容です.
`,
			mustNot: []string{"TASK_COMPLETION_UUID", "12345678-1234-4000-8000-123456789abc"},
		},
		{
			name: "handles multiple UUID occurrences",
			input: `タスク1: 完了マーカー TASK_COMPLETION_UUID: aaaa0000-0000-4000-8000-000000000000
【永続化タスク (issue #252)】完了時に TASK_COMPLETION_UUID: bbbb0000-0000-4000-8000-000000000000 を出力。
タスク2: その他の作業`,
			want:    `タスク1: 完了マーカー \nタスク2: その他の作業\n`,
			mustNot: []string{"TASK_COMPLETION_UUID", "aaaa0000", "bbbb0000", "永続化タスク"},
		},
		{
			name:    "no-op when no markers present",
			input:   `通常のタスク内容です。\nUUID は含まれていません。`,
			want:    `通常のタスク内容です.\nUUID は含まれていません.` + "\n",
			mustNot: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cleanInitialPrompt(tt.input)

			// mustNot のチェック: これらの文字列が含まれていてはいけない
			for _, forbidden := range tt.mustNot {
				if containsString(got, forbidden) {
					t.Errorf("cleanInitialPrompt() result must not contain %q, but got:\n%s", forbidden, got)
				}
			}

			// 結果が空でないことを確認（元の内容が完全に消えていないか）
			if len(tt.input) > 0 && len(got) == 0 {
				t.Errorf("cleanInitialPrompt() removed all content, expected some content to remain")
			}
		})
	}
}
