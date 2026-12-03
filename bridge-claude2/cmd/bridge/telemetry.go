// telemetry.go — OTLP span emit for bridge-claude2 (issue #267)
//
// Python bridge-claude の telemetry.py 相当 (issue #90, #92, #265 の Go 移植)。
//
// AGENT_HUB_TELEMETRY_URL 未設定の場合は全操作がサイレント skip (opt-in)。
// 設定されている場合は OTLP/HTTP protobuf で span emit する。
//
// span 属性 (GenAI semantic conventions):
//   - message.id:                       受信 agent-hub message ID (caused_by_id)
//   - gen_ai.system:                    固定値 "anthropic" (issue #265)
//   - gen_ai.request.model:             実応答モデル名 (stream-json 由来、未取得時は要求モデル→claude-default) (issue #242)
//   - gen_ai.response.model:            実応答モデル名 (取得できた場合のみ) (issue #242)
//   - gen_ai.usage.input_tokens:        input tokens
//   - gen_ai.usage.output_tokens:       output tokens
//   - gen_ai.usage.cache_read.input_tokens: cache read tokens
//   - gen_ai.usage.cost_usd:            推定コスト (USD)、nil なら omit
//
// tool_use ごとの child span "tool.<name>" (issue #510, Python #109 相当):
//   - message.id / tool.name / duration_ms
//   - tool.args.<key>:                  sanitize 済みの引数 (toolspan.go)
//
// span 文脈 (Python #92 相当):
//
//	caused_by_id (受信メッセージ UUID) を parent span context として設定する。
//	trace_id = UUID 全 128 bit、parent_span_id = UUID 高位 64 bit。
//	これにより caused_by の連鎖が otelite 上で親子関係として辿れる。
package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

var (
	globalTracer trace.Tracer
	globalTP     *sdktrace.TracerProvider
	telOnce      sync.Once
)

// initTelemetry は OTLP tracer を初期化する。sync.Once で 1 度だけ実行される。
// AGENT_HUB_TELEMETRY_URL 未設定なら no-op。
// runWorker の前 (main で) 呼ぶこと。
func initTelemetry(serviceName string) {
	telOnce.Do(func() {
		url := os.Getenv("AGENT_HUB_TELEMETRY_URL")
		if url == "" {
			slog.Debug("[telemetry] AGENT_HUB_TELEMETRY_URL not set — OTLP disabled (opt-in)")
			return
		}

		endpoint := strings.TrimRight(url, "/")
		exp, err := otlptracehttp.New(context.Background(),
			otlptracehttp.WithEndpointURL(endpoint+"/v1/traces"),
		)
		if err != nil {
			slog.Warn("[telemetry] failed to create OTLP exporter — telemetry disabled", "err", err)
			return
		}

		res, err := resource.New(context.Background(),
			resource.WithAttributes(semconv.ServiceName(serviceName)),
		)
		if err != nil {
			res = resource.Default()
		}

		tp := sdktrace.NewTracerProvider(
			sdktrace.WithBatcher(exp),
			sdktrace.WithResource(res),
		)

		globalTP = tp
		globalTracer = tp.Tracer(bridgeType)
		slog.Info("[telemetry] OTLP span emit enabled", "endpoint", endpoint, "service", serviceName)
	})
}

// telemetryShutdownTimeout は shutdownTelemetry が flush を待つ上限 (issue #404)。
// span は best-effort なので、OTLP 先が応答しないときは取りこぼしても停止を優先する。
// 期限なしだと BatchSpanProcessor の ExportTimeout (既定 30s) まで exit が遅れる。
const telemetryShutdownTimeout = 3 * time.Second

// shutdownTelemetry は TracerProvider を正常停止し、バッファ内 span を flush する。
// flush は telemetryShutdownTimeout で打ち切る (issue #404)。
// main で defer 呼び出しすること。AGENT_HUB_TELEMETRY_URL 未設定時は no-op。
func shutdownTelemetry() {
	if globalTP == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), telemetryShutdownTimeout)
	defer cancel()
	if err := globalTP.Shutdown(ctx); err != nil {
		slog.Warn("[telemetry] TracerProvider shutdown error", "err", err)
	}
}

// resolveSpanModel は span に記録するモデル名を決定する (issue #242)。
// 優先順位: 実応答モデル (stream-json の assistant.message.model) > 要求モデル (cfg.Model)
// > "claude-default" fallback。
// AGENT_HUB_MODEL 未設定 (requestModel 空) でも responseModel が取れていれば実モデル名が残る。
func resolveSpanModel(responseModel, requestModel string) string {
	return orDefault(responseModel, orDefault(requestModel, "claude-default"))
}

// emitSpan は 1 メッセージ処理後に OTLP span を emit する (issue #267)。
// globalTracer が nil (AGENT_HUB_TELEMETRY_URL 未設定) の場合はサイレント skip。
// 例外は slog.Warn で読み捨て — span 失敗で bridge を停止させない。
//
// requestModel は cfg.Model (= AGENT_HUB_MODEL の要求モデル、未設定なら空)。
// usage.Model は stream-json から抽出した実応答モデル (issue #242)。
// span の gen_ai.request.model には resolveSpanModel で解決した実モデルを乗せ、
// otelite の by_model 集計が実モデルで割れるようにする (claude-default 丸めの解消)。
func emitSpan(causedByID, requestModel string, usage queryUsage) {
	if globalTracer == nil {
		return
	}
	model := resolveSpanModel(usage.Model, requestModel)
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("[telemetry] emitSpan panic (non-fatal)", "recover", r)
		}
	}()

	traceID, err := uuidToTraceID(causedByID)
	if err != nil {
		slog.Warn("[telemetry] invalid causedByID for traceID", "err", err)
		return
	}
	parentSpanID, err := uuidToSpanID(causedByID)
	if err != nil {
		slog.Warn("[telemetry] invalid causedByID for spanID", "err", err)
		return
	}

	// caused_by_id を phantom parent として設定 (Python #92 相当)。
	// これにより otelite 上で caused_by チェーンが親子関係として見える。
	parentCtx := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     parentSpanID,
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), parentCtx)

	rootCtx, span := globalTracer.Start(ctx, "bridge_claude2.send_message")
	defer span.End()

	attrs := []attribute.KeyValue{
		attribute.String("message.id", causedByID),
		attribute.String("gen_ai.system", "anthropic"),
		attribute.String("gen_ai.request.model", model),
		attribute.Int("gen_ai.usage.input_tokens", usage.InputTokens),
		attribute.Int("gen_ai.usage.output_tokens", usage.OutputTokens),
		attribute.Int("gen_ai.usage.cache_read.input_tokens", usage.CacheReadInputTokens),
	}
	// issue #242: 実応答モデルが取れた場合は semconv 準拠で gen_ai.response.model も乗せる。
	// (gen_ai.request.model は集計互換のため実モデルを乗せているが、厳密な応答モデルはこちら)
	if usage.Model != "" {
		attrs = append(attrs, attribute.String("gen_ai.response.model", usage.Model))
	}
	if usage.TotalCostUSD != nil {
		attrs = append(attrs, attribute.Float64("gen_ai.usage.cost_usd", *usage.TotalCostUSD))
	}
	span.SetAttributes(attrs...)

	if usage.IsError {
		span.SetStatus(codes.Error, "claude result error")
	} else {
		span.SetStatus(codes.Ok, "")
	}

	emitToolSpans(rootCtx, causedByID, usage.ToolUses)

	slog.Debug("[telemetry] span emitted",
		"caused_by", causedByID,
		"model", model,
		"input_tokens", usage.InputTokens,
		"output_tokens", usage.OutputTokens,
		"cache_read_tokens", usage.CacheReadInputTokens,
		"is_error", usage.IsError,
		"tools", len(usage.ToolUses),
	)
}

// emitToolSpans は ctx の span を親に、tool_use ごとの child span を出す (issue #510)。
// 開始・終了時刻は stream-json を読んだ時点のものを指定する。
func emitToolSpans(ctx context.Context, causedByID string, tools []toolUseRecord) {
	for _, tu := range tools {
		_, child := globalTracer.Start(ctx, "tool."+tu.Name, trace.WithTimestamp(tu.Start))
		attrs := []attribute.KeyValue{
			attribute.String("message.id", causedByID),
			attribute.String("tool.name", tu.Name),
			attribute.Int64("duration_ms", max(0, tu.End.Sub(tu.Start).Milliseconds())),
		}
		for k, v := range tu.Args {
			attrs = append(attrs, attribute.String("tool.args."+k, v))
		}
		child.SetAttributes(attrs...)
		if tu.IsError {
			child.SetStatus(codes.Error, "tool result error")
		} else {
			child.SetStatus(codes.Ok, "")
		}
		child.End(trace.WithTimestamp(tu.End))
	}
}

// uuidToTraceID は UUID 文字列を OTel trace.TraceID (128-bit) に変換する。
// Python の _uuid_to_trace_id_int 相当。
func uuidToTraceID(uuidStr string) (trace.TraceID, error) {
	h := strings.ReplaceAll(uuidStr, "-", "")
	if len(h) != 32 {
		return trace.TraceID{}, fmt.Errorf("invalid UUID hex length (%d): %q", len(h), uuidStr)
	}
	b, err := hex.DecodeString(h)
	if err != nil {
		return trace.TraceID{}, fmt.Errorf("UUID hex decode: %w", err)
	}
	var id trace.TraceID
	copy(id[:], b)
	return id, nil
}

// uuidToSpanID は UUID 文字列を OTel trace.SpanID (64-bit) に変換する。
// UUID の先頭 16 hex 文字 (高位 64 bit) を使う。
// Python の _uuid_to_span_id_int 相当。
func uuidToSpanID(uuidStr string) (trace.SpanID, error) {
	h := strings.ReplaceAll(uuidStr, "-", "")
	if len(h) != 32 {
		return trace.SpanID{}, fmt.Errorf("invalid UUID hex length (%d): %q", len(h), uuidStr)
	}
	b, err := hex.DecodeString(h[:16])
	if err != nil {
		return trace.SpanID{}, fmt.Errorf("UUID spanID hex decode: %w", err)
	}
	var id trace.SpanID
	copy(id[:], b)
	return id, nil
}
