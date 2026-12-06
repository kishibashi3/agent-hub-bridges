package gateway

// 依頼の状態と GitHub への書き込みの結果。監査の記録と GitHub の呼び出しの両方が使う。
const (
	stateQueued  = "queued"
	stateJudging = "judging" // 本文の判定の最中。ここで落ちた行は再判定しない (#540)
	stateRunning = "running"
	stateDone    = "done"
	stateFailed  = "failed"
	stateUnknown = "unknown"
)

// result は書き込み 1 回の結果。
type result struct {
	state      string // stateDone / stateFailed / stateUnknown
	httpStatus int
	requestID  string
	url        string
	reason     string // 送り主に返す断りの語 (§3.4)。該当しなければ空
	summary    string // 送り主に返す短い説明
	detail     string // GitHub の応答の原文。監査にだけ残す
}
