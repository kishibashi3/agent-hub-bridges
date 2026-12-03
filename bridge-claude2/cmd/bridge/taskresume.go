// taskresume.go — 永続化タスクの中だけの --resume (issue #514)
//
// 同じ 1 通を処理する継続ターンは、前のターンの CLI session を引き継ぐ。タスクをまたいでは
// 引き継がない。session は runPersistentTask のローカル変数にだけ持ち、claudeRunner・
// rootSessionStore (段 3)・statefile には書かない。
package main

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
)

// taskResumeEnv は継続ターンの --resume を有効にする env (既定は無効)。
const taskResumeEnv = "ENABLE_PERSISTENT_TASK_RESUME"

// enableTaskResume は継続ターンの --resume が有効かどうかを返す。
func enableTaskResume() bool {
	return os.Getenv(taskResumeEnv) == "true"
}

// logTaskResume は起動時に resume の設定を出す。完了マーカーが無効だと継続ターンが無く、
// resume は効かないので warning にする。
func logTaskResume() {
	if !enableTaskResume() {
		return
	}
	if !enableCompletionMarker() {
		slog.Warn("[persistent] " + taskResumeEnv + " has no effect without " +
			"ENABLE_PERSISTENT_TASK_COMPLETION_MARKER=true (no continuation turns)")
		return
	}
	slog.Info("[persistent] task-scoped resume enabled", "env", taskResumeEnv)
}

// taskSession は 1 つの永続化タスクの中で引き継ぐ CLI session。
type taskSession struct {
	// id は次のターンの --resume に渡す session id。空なら fresh。
	id string
	// totalCost は直近のターンで CLI が返した total_cost_usd (session の累計)。nil = 不明。
	totalCost *float64
}

// observe は 1 ターンの結果を取り込み、そのターンの cost を返す (分からなければ nil)。
// resumeID はそのターンで --resume に渡した値。
// --resume した query の total_cost_usd は session の累計で返る (claude 2.1.332 で実測。
// usage の token 数はそのターンの分) ので、前のターンの累計を引く。
func (s *taskSession) observe(resumeID string, usage queryUsage) *float64 {
	prev := s.totalCost
	if usage.SessionID != "" {
		s.id = usage.SessionID
	}
	if usage.ResultReceived {
		s.totalCost = usage.TotalCostUSD
	}
	if resumeID == "" || usage.TotalCostUSD == nil {
		return usage.TotalCostUSD
	}
	if usage.SessionID != resumeID || prev == nil || *usage.TotalCostUSD < *prev {
		// 別の session の値、累計の前回値が無い、累計になっていない値。このターンの分は分からない
		return nil
	}
	cost := *usage.TotalCostUSD - *prev
	return &cost
}

// formatCost はログに載せる cost の文字列を返す (nil なら空)。
func formatCost(cost *float64) string {
	if cost == nil {
		return ""
	}
	return strconv.FormatFloat(*cost, 'f', -1, 64)
}

// resumedTurnPrompt は resume したターンの継続プロンプトを返す。元のタスクは session に
// 残っているので付けない (毎ターン付けると同じ指示が会話に積まれる)。完了マーカーは毎ターン付ける。
func resumedTurnPrompt(turn, maxTurns int, marker string) string {
	return fmt.Sprintf(
		"【継続ターン %d / %d】\n\n"+
			"作業を続けてください。作業が終わったら、必ず以下の完了マーカーを**正確に**出力してください:\n%s",
		turn, maxTurns, marker)
}
