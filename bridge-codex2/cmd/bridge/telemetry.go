// telemetry.go — OTLP span emit for bridge-codex2
//
// bridge-claude2 の telemetry.go 相当 (issue #267)。
//
// root span の gen_ai.usage.* は turn.completed.usage から取る (usage.go)。値が分からない便では
// 属性を付けない。tool item ごとの child span "tool.<name>" の属性は bridge-claude2 (issue #510) と
// 同じ: message.id / tool.name / duration_ms / tool.args.<key> (toolspan.go)。
//
// AGENT_HUB_TELEMETRY_URL 未設定の場合は全操作がサイレント skip (opt-in)。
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

// queryUsage は runner.query() が返す token usage + エラー情報。
type queryUsage struct {
	// UsageKnown は token 数が分かっているか (usage.go)。false なら下の 3 つは意味を持たない。
	UsageKnown           bool
	InputTokens          int
	OutputTokens         int
	CacheReadInputTokens int
	TotalCostUSD         *float64
	IsError              bool
	// RepliedCausedBy は内側 codex の agent-hub send_message が成功した呼び出しの caused_by 一覧
	// (issue #336 #4)。処理中の inbound への返信済み判定と、先回り返信の skip に使う。
	RepliedCausedBy []string
	// UnfinishedCommands は、終わらないままターンが終わり、codex の終了と一緒に止まったコマンド
	// (issue #397)。依頼主に止まったことを知らせるのに使う。
	UnfinishedCommands []string
	// SkippedLines は上限超えで読み捨てた JSONL 行の数 (issue #433)。
	// 完了を見落とした可能性があるため、通知の文言を弱めるのに使う。
	SkippedLines int
	// ToolUses は item.completed まで観測できた tool の記録 (issue #512: child span 用)。
	ToolUses []toolUseRecord
	// ThreadID と threadTotal は thread.started / turn.completed の値 (usage.go)。
	ThreadID    string
	threadTotal *codexUsage
}

// repliedTo は caused_by=msgID の send_message が成功していたかを返す。
func (u queryUsage) repliedTo(msgID string) bool {
	for _, id := range u.RepliedCausedBy {
		if id == msgID {
			return true
		}
	}
	return false
}

var (
	globalTracer trace.Tracer
	globalTP     *sdktrace.TracerProvider
	telOnce      sync.Once
)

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
		globalTracer = tp.Tracer("bridge-codex2")
		slog.Info("[telemetry] OTLP span emit enabled", "endpoint", endpoint, "service", serviceName)
	})
}

// telemetryShutdownTimeout は shutdownTelemetry が flush を待つ上限 (issue #411、#404 と同じ)。
// span は best-effort なので、OTLP 先が応答しないときは取りこぼしても停止を優先する。
// 期限なしだと BatchSpanProcessor の ExportTimeout (既定 30s) まで exit が遅れる。
const telemetryShutdownTimeout = 3 * time.Second

// shutdownTelemetry は TracerProvider を停止し、バッファ内 span を flush する。
// flush は telemetryShutdownTimeout で打ち切る (issue #411)。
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

func emitSpan(causedByID, model string, usage queryUsage) {
	if globalTracer == nil {
		return
	}
	model = orDefault(model, "codex-default")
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

	parentCtx := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     parentSpanID,
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), parentCtx)

	rootCtx, span := globalTracer.Start(ctx, "bridge_codex2.send_message")
	defer span.End()

	attrs := []attribute.KeyValue{
		attribute.String("message.id", causedByID),
		attribute.String("gen_ai.system", "openai"),
		attribute.String("gen_ai.request.model", model),
	}
	if usage.UsageKnown {
		attrs = append(attrs,
			attribute.Int("gen_ai.usage.input_tokens", usage.InputTokens),
			attribute.Int("gen_ai.usage.output_tokens", usage.OutputTokens),
			attribute.Int("gen_ai.usage.cache_read.input_tokens", usage.CacheReadInputTokens),
		)
	}
	if usage.TotalCostUSD != nil {
		attrs = append(attrs, attribute.Float64("gen_ai.usage.cost_usd", *usage.TotalCostUSD))
	}
	span.SetAttributes(attrs...)

	if usage.IsError {
		span.SetStatus(codes.Error, "codex result error")
	} else {
		span.SetStatus(codes.Ok, "")
	}

	emitToolSpans(rootCtx, causedByID, usage.ToolUses)

	slog.Debug("[telemetry] span emitted",
		"caused_by", causedByID,
		"model", model,
		"usage_known", usage.UsageKnown,
		"input_tokens", usage.InputTokens,
		"output_tokens", usage.OutputTokens,
		"cache_read_tokens", usage.CacheReadInputTokens,
		"tools", len(usage.ToolUses),
		"is_error", usage.IsError,
	)
}

// emitToolSpans は ctx の span を親に、tool item ごとの child span を出す (issue #512)。
// 開始・終了時刻は codex の JSONL を読んだ時点のものを指定する。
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
