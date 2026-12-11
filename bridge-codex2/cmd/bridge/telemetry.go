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
	"log/slog"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge/otel"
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

// turnObserver は 1 ターンの計測の口。AGENT_HUB_TELEMETRY_URL 未設定 (または initTelemetry 前) は何もしない。
// 実装は SDK の go/bridge/otel (別 module)。span の形は bridge-claude2 (issue #267・#510) と同じ。
var (
	turnObserver bridge.TurnObserver = bridge.NopTurnObserver{}
	otelObserver *otel.Observer
)

// codexOtelConfig は codex2 の span の設定。requestModel は cfg.Model (AGENT_HUB_MODEL、未設定なら空)。
func codexOtelConfig(serviceName, requestModel string) otel.Config {
	return otel.Config{
		ServiceName:  serviceName,
		TracerName:   "bridge-codex2",
		SpanName:     "bridge_codex2.send_message",
		GenAISystem:  "openai",
		RequestModel: requestModel,
		DefaultModel: "codex-default",
		ErrorStatus:  "codex result error",
	}
}

// initTelemetry は AGENT_HUB_TELEMETRY_URL があれば OTLP の送り先を作る (opt-in)。
func initTelemetry(serviceName, requestModel string) {
	if otelObserver != nil {
		return
	}
	otelObserver = otel.NewFromEnv(codexOtelConfig(serviceName, requestModel))
	turnObserver = otelObserver
}

// telemetryShutdownTimeout は shutdownTelemetry が flush を待つ上限 (issue #411)。SDK の otel.ShutdownTimeout と同じ。
const telemetryShutdownTimeout = otel.ShutdownTimeout

// shutdownTelemetry は TracerProvider を止め、バッファ内 span を flush する (上限 telemetryShutdownTimeout)。
func shutdownTelemetry() {
	if otelObserver != nil {
		otelObserver.Shutdown()
	}
}

// turnResult は codex2 の queryUsage を SDK の TurnResult に写す。
func (u queryUsage) turnResult() bridge.TurnResult {
	return bridge.TurnResult{
		UsageKnown:           u.UsageKnown,
		InputTokens:          u.InputTokens,
		OutputTokens:         u.OutputTokens,
		CacheReadInputTokens: u.CacheReadInputTokens,
		TotalCostUSD:         u.TotalCostUSD,
		IsError:              u.IsError,
		SessionID:            u.ThreadID,
		ToolUses:             u.ToolUses,
	}
}

// emitSpan は 1 メッセージ処理後に TurnObserver へ結果を渡す (issue #267)。span の出し方は go/bridge/otel。
func emitSpan(causedByID string, usage queryUsage) {
	msg := agenthub.Message{ID: causedByID}
	ctx := turnObserver.TurnStarted(context.Background(), msg)
	turnObserver.TurnFinished(ctx, msg, usage.turnResult(), nil)
	slog.Debug("[telemetry] turn finished", "caused_by", causedByID, "tools", len(usage.ToolUses))
}
