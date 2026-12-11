package main

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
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

// codex2 固有の root span の設定 (codexOtelConfig): 既定のモデル名・要求モデル・system・error の文言。
// PR #579 の reviewer Suggestion 1。載せ替え前後で span が変わらないことを、コードを読むだけでなく
// テストで固定する。
func TestCodexOtelConfig_RootSpan(t *testing.T) {
	const id = "d4a8211b-dcae-4fac-a5cf-3fd154104dc9"
	run := func(requestModel string, u queryUsage) tracetest.SpanStub {
		t.Helper()
		exp := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
		prev := turnObserver
		turnObserver = otel.NewWithTracerProvider(tp, codexOtelConfig("@test", requestModel))
		defer func() { turnObserver = prev }()
		emitSpan(id, u)
		spans := exp.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		return spans[0]
	}

	root := run("", queryUsage{})
	got := attrMap(root.Attributes)
	if root.Name != "bridge_codex2.send_message" || got["gen_ai.system"] != "openai" || got["gen_ai.request.model"] != "codex-default" {
		t.Errorf("default: name=%s attrs=%v", root.Name, got)
	}
	if root.Status.Code.String() != "Ok" {
		t.Errorf("status = %+v", root.Status)
	}

	if got := attrMap(run("gpt-test", queryUsage{}).Attributes); got["gen_ai.request.model"] != "gpt-test" {
		t.Errorf("request model = %q, want gpt-test", got["gen_ai.request.model"])
	}

	root = run("", queryUsage{IsError: true})
	if root.Status.Code.String() != "Error" || root.Status.Description != "codex result error" {
		t.Errorf("error status = %+v", root.Status)
	}
}
