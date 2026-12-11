package main

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge/otel"
)

// TestShutdownTelemetryBounded は OTLP 先が accept するが応答しないとき、
// shutdownTelemetry が telemetryShutdownTimeout 程度で戻ることを確かめる (issue #411)。
// 期限なしだと BatchSpanProcessor の ExportTimeout (既定 30s) まで戻らない。
func TestShutdownTelemetryBounded(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var conns []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c) // 読みも書きもしない (応答しない OTLP 先)
			mu.Unlock()
		}
	}()
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	}()

	// 本番と同じ経路 (AGENT_HUB_TELEMETRY_URL → initTelemetry) で、応答しない送り先を指す。
	t.Setenv(otel.TelemetryURLEnv, "http://"+ln.Addr().String())
	prevObs, prevTurn := otelObserver, turnObserver
	otelObserver, turnObserver = nil, bridge.NopTurnObserver{}
	defer func() { otelObserver, turnObserver = prevObs, prevTurn }()
	initTelemetry("@test", "")
	emitSpan("d4a8211b-dcae-4fac-a5cf-3fd154104dc9", queryUsage{})

	start := time.Now()
	shutdownTelemetry()
	elapsed := time.Since(start)
	if elapsed > telemetryShutdownTimeout+2*time.Second {
		t.Fatalf("shutdownTelemetry took %v, want <= %v", elapsed, telemetryShutdownTimeout+2*time.Second)
	}
}
