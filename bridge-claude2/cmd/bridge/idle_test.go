// idle_test.go — warm idle タイムアウト機能のテスト (issue #453)
package main

import (
	"testing"
	"time"
)

// TestResetIdleTimer は resetIdleTimer のユニットテスト。
func TestResetIdleTimer(t *testing.T) {
	t.Run("nil timer", func(t *testing.T) {
		// nil timer の場合は何もしない（panic しない）
		resetIdleTimer(nil, 10*time.Second)
	})

	t.Run("reset timer", func(t *testing.T) {
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()

		// タイマーをリセット
		resetIdleTimer(timer, 200*time.Millisecond)

		// リセット後、100ms では発火しない
		select {
		case <-timer.C:
			t.Fatal("timer fired too early")
		case <-time.After(150 * time.Millisecond):
			// OK: まだ発火していない
		}

		// 200ms 後に発火する
		select {
		case <-timer.C:
			// OK: タイマーが発火した
		case <-time.After(100 * time.Millisecond):
			t.Fatal("timer did not fire")
		}
	})

	t.Run("reset fired timer", func(t *testing.T) {
		timer := time.NewTimer(10 * time.Millisecond)
		defer timer.Stop()

		// タイマーが発火するまで待つ
		<-timer.C

		// 発火済みタイマーをリセット
		resetIdleTimer(timer, 100*time.Millisecond)

		// リセット後、100ms 後に発火する
		select {
		case <-timer.C:
			// OK: タイマーが発火した
		case <-time.After(150 * time.Millisecond):
			t.Fatal("timer did not fire after reset")
		}
	})
}

// TestResolveIdleTimeout は resolveIdleTimeout のユニットテスト。
func TestResolveIdleTimeout(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv("IDLE_TIMEOUT_SECONDS", "")
		timeout, err := resolveIdleTimeout()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if timeout != 900*time.Second {
			t.Fatalf("expected 900s, got %v", timeout)
		}
	})

	t.Run("custom value", func(t *testing.T) {
		t.Setenv("IDLE_TIMEOUT_SECONDS", "1200")
		timeout, err := resolveIdleTimeout()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if timeout != 1200*time.Second {
			t.Fatalf("expected 1200s, got %v", timeout)
		}
	})

	t.Run("float value", func(t *testing.T) {
		t.Setenv("IDLE_TIMEOUT_SECONDS", "60.5")
		timeout, err := resolveIdleTimeout()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expected := time.Duration(60.5 * float64(time.Second))
		if timeout != expected {
			t.Fatalf("expected %v, got %v", expected, timeout)
		}
	})

	t.Run("zero disables timeout", func(t *testing.T) {
		t.Setenv("IDLE_TIMEOUT_SECONDS", "0")
		timeout, err := resolveIdleTimeout()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if timeout != 0 {
			t.Fatalf("expected 0, got %v", timeout)
		}
	})

	t.Run("invalid value", func(t *testing.T) {
		t.Setenv("IDLE_TIMEOUT_SECONDS", "invalid")
		_, err := resolveIdleTimeout()
		if err == nil {
			t.Fatal("expected error for invalid value")
		}
	})

	t.Run("negative value", func(t *testing.T) {
		t.Setenv("IDLE_TIMEOUT_SECONDS", "-100")
		_, err := resolveIdleTimeout()
		if err == nil {
			t.Fatal("expected error for negative value")
		}
	})
}
