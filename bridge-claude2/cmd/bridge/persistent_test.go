package main

import (
	"context"
	"os"
	"testing"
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
