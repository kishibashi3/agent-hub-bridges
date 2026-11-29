package main

import (
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

// TestResolveInboxPollInterval は safety-net poll 間隔の解決優先順位を検証する (issue #234)。
// AGENT_HUB_INBOX_POLL_INTERVAL_S env → 30s デフォルト
func TestResolveInboxPollInterval(t *testing.T) {
	tests := []struct {
		name    string
		envVal  string
		wantD   time.Duration
		wantLog bool // 不正値 → デフォルト + warn ログ
	}{
		{
			name:   "env=unset → default 30s",
			envVal: "",
			wantD:  30 * time.Second,
		},
		{
			name:   "env=60 → 60s",
			envVal: "60",
			wantD:  60 * time.Second,
		},
		{
			name:   "env=15.5 → 15.5s",
			envVal: "15.5",
			wantD:  time.Duration(15.5 * float64(time.Second)),
		},
		{
			name:    "env=invalid → default 30s (warn)",
			envVal:  "notanumber",
			wantD:   30 * time.Second,
			wantLog: true,
		},
		{
			name:    "env=0 → default 30s (warn: non-positive)",
			envVal:  "0",
			wantD:   30 * time.Second,
			wantLog: true,
		},
		{
			name:    "env=-5 → default 30s (warn: non-positive)",
			envVal:  "-5",
			wantD:   30 * time.Second,
			wantLog: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envVal != "" {
				t.Setenv(inboxPollIntervalEnv, tc.envVal)
			} else {
				os.Unsetenv(inboxPollIntervalEnv)
			}

			got := resolveInboxPollInterval()
			if got != tc.wantD {
				t.Errorf("got %v, want %v", got, tc.wantD)
			}
		})
	}
}

// TestParseConfig_SubprocessTimeoutDefaults は subprocess-timeout の解決優先順位を検証する。
// --subprocess-timeout フラグ (-1=未指定) → AGENT_HUB_SUBPROCESS_TIMEOUT env → 30m デフォルト (issue #226)
func TestParseConfig_SubprocessTimeoutDefaults(t *testing.T) {
	// parseConfig は flag.Parse() に依存するため直接呼べないが、
	// 解決ロジックだけを抽出して検証するヘルパーを使う。
	tests := []struct {
		name    string
		flagVal time.Duration // -1 = フラグ未指定 (デフォルト動作)
		envVal  string
		wantD   time.Duration
		wantErr bool
	}{
		{
			name:    "flag=-1 env=unset → default 30m",
			flagVal: -1,
			envVal:  "",
			wantD:   30 * time.Minute,
		},
		{
			name:    "flag=-1 env=1h → 1h",
			flagVal: -1,
			envVal:  "1h",
			wantD:   time.Hour,
		},
		{
			name:    "flag=-1 env=0 → 0 (no timeout)",
			flagVal: -1,
			envVal:  "0",
			wantD:   0,
		},
		{
			name:    "flag=0 env=1h → flag wins (0 = no timeout)",
			flagVal: 0,
			envVal:  "1h",
			wantD:   0,
		},
		{
			name:    "flag=5m env=1h → flag wins (5m)",
			flagVal: 5 * time.Minute,
			envVal:  "1h",
			wantD:   5 * time.Minute,
		},
		{
			name:    "flag=-1 env=invalid → error",
			flagVal: -1,
			envVal:  "notaduration",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envVal != "" {
				t.Setenv("AGENT_HUB_SUBPROCESS_TIMEOUT", tc.envVal)
			} else {
				os.Unsetenv("AGENT_HUB_SUBPROCESS_TIMEOUT")
			}

			got, err := resolveSubprocessTimeout(tc.flagVal)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantD {
				t.Errorf("got %v, want %v", got, tc.wantD)
			}
		})
	}
}

// TestParseConfig_MaxQueryRetriesDefaults は max-query-retries の解決優先順位を検証する。
func TestParseConfig_MaxQueryRetriesDefaults(t *testing.T) {
	tests := []struct {
		name    string
		flagVal int // -1 = フラグ未指定
		envVal  string
		wantN   int
		wantErr bool
	}{
		{
			name:    "flag=-1 env=unset → default 2",
			flagVal: -1,
			envVal:  "",
			wantN:   2,
		},
		{
			name:    "flag=-1 env=5 → 5",
			flagVal: -1,
			envVal:  "5",
			wantN:   5,
		},
		{
			name:    "flag=-1 env=0 → 0 (no retry)",
			flagVal: -1,
			envVal:  "0",
			wantN:   0,
		},
		{
			name:    "flag=3 env=5 → flag wins (3)",
			flagVal: 3,
			envVal:  "5",
			wantN:   3,
		},
		{
			name:    "flag=-1 env=invalid → error",
			flagVal: -1,
			envVal:  "notanint",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envVal != "" {
				t.Setenv("AGENT_HUB_MAX_QUERY_RETRIES", tc.envVal)
			} else {
				os.Unsetenv("AGENT_HUB_MAX_QUERY_RETRIES")
			}

			got, err := resolveMaxQueryRetries(tc.flagVal)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantN {
				t.Errorf("got %d, want %d", got, tc.wantN)
			}
		})
	}
}

// TestBuildGitHubFooter は footer が真値から正しく組成され、欠けた値は
// 「省略」に倒れる (嘘を出さない) ことを検証する (issue #245)。
func TestBuildGitHubFooter(t *testing.T) {
	const bt = "bridge-claude2"
	tests := []struct {
		name   string
		handle string
		model  string
		want   string
	}{
		{
			name:   "model present",
			handle: "ntv-reviewer",
			model:  "opus-4.8",
			want:   "@ntv-reviewer [bridge-claude2 · opus-4.8] (operator-supervised)",
		},
		{
			name:   "model omitted when empty",
			handle: "ntv-reviewer",
			model:  "",
			want:   "@ntv-reviewer [bridge-claude2] (operator-supervised)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildGitHubFooter(tc.handle, bt, tc.model); got != tc.want {
				t.Errorf("buildGitHubFooter() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFormatPrompt_FooterInjection は footer が非空なら指示が注入され、
// 空なら base prompt のみになることを検証する (issue #245)。
func TestFormatPrompt_FooterInjection(t *testing.T) {
	msg := agenthub.Message{
		ID:     "msg-1",
		Sender: "@alice",
		To:     "@bob",
		Body:   "hello",
	}
	footer := "@bob [bridge-claude2 · opus-4.8] (operator-supervised)"

	withFooter := formatPrompt("@bob", msg, footer, "", time.Now())
	if !strings.Contains(withFooter, footer) {
		t.Errorf("formatPrompt() should contain footer literal %q", footer)
	}
	if !strings.Contains(withFooter, "GitHub 投稿ルール") {
		t.Error("formatPrompt() should contain the footer instruction header")
	}

	withoutFooter := formatPrompt("@bob", msg, "", "", time.Now())
	if strings.Contains(withoutFooter, "GitHub 投稿ルール") {
		t.Error("formatPrompt() with empty footer should not inject the footer instruction")
	}
}

// TestTruncate_RuneBoundary: truncate はマルチバイト文字の途中で切らない (issue #288)。
func TestTruncate_RuneBoundary(t *testing.T) {
	cases := []struct {
		s    string
		n    int
		want string
	}{
		{"abc", 5, "abc"},
		{"abcdef", 3, "abc..."},
		{"あいう", 3, "あいう"},
		{"あいうえ", 2, "あい..."},
		{"aあbい", 3, "aあb..."},
		{"", 0, ""},
		{"abc", 0, "..."},
	}
	for _, c := range cases {
		got := truncate(c.s, c.n)
		if got != c.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", c.s, c.n, got, c.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("truncate(%q, %d) = %q is not valid UTF-8", c.s, c.n, got)
		}
	}
}

// TestResolveIdleTimeout は idle timeout の解決優先順位を検証する (issue #453)。
// IDLE_TIMEOUT_SECONDS env → 900s デフォルト
func TestResolveIdleTimeout(t *testing.T) {
	tests := []struct {
		name    string
		envVal  string
		wantD   time.Duration
		wantErr bool
	}{
		{
			name:   "env=unset → default 900s",
			envVal: "",
			wantD:  900 * time.Second,
		},
		{
			name:   "env=0 → disabled",
			envVal: "0",
			wantD:  0,
		},
		{
			name:   "env=300 → 300s",
			envVal: "300",
			wantD:  300 * time.Second,
		},
		{
			name:   "env=1800 → 1800s",
			envVal: "1800",
			wantD:  1800 * time.Second,
		},
		{
			name:   "env=60.5 → 60.5s",
			envVal: "60.5",
			wantD:  time.Duration(60.5 * float64(time.Second)),
		},
		{
			name:    "env=invalid → error",
			envVal:  "notanumber",
			wantErr: true,
		},
		{
			name:    "env=-1 → error",
			envVal:  "-1",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envVal == "" {
				os.Unsetenv("IDLE_TIMEOUT_SECONDS")
			} else {
				os.Setenv("IDLE_TIMEOUT_SECONDS", tt.envVal)
			}
			defer os.Unsetenv("IDLE_TIMEOUT_SECONDS")

			got, err := resolveIdleTimeout()
			if tt.wantErr {
				if err == nil {
					t.Errorf("resolveIdleTimeout() error = nil, wantErr %v", tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Errorf("resolveIdleTimeout() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.wantD {
				t.Errorf("resolveIdleTimeout() = %v, want %v", got, tt.wantD)
			}
		})
	}
}
