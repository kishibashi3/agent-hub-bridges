// runner.go — claudeRunner (on-demand subprocess モード)
//
// Python の ClaudeRunner + ClaudeSDKClient と同じ役割を担うが、
// subprocess の寿命は 1 query/compact に限定する (on-demand)。
//
// Python bridge との構造的な違いはここだけ:
//
//	Python: ClaudeSDKClient が subprocess を alive に保ち複数 query を流す (persistent)
//	Go:     query()/compact() ごとに spawn して完了後に exit させる (on-demand)
//
// それ以外 (agent-hub 接続 / reconnect / journal / cursor / commands / compact watchdog) は
// worker.py と同じ構造を worker.go で維持する。
//
// 文脈は 1 通ごとにゼロ (段 1、contextstage.go)。stdin の user message に per-sender の
// session_id を入れているが、CLI はこの値で会話を復元しない (spawn ごとに新しい session が
// 作られる。issue #406 で実機確認)。復元には --resume が要る。--resume を渡すのは永続化タスクの
// 継続ターンだけで、同じ 1 通の中に限る (issue #514、taskresume.go)。
//
// blocking command 阻止 (issue #101, #345):
// initialize で PreToolUse フックを登録し、CLI から届く hook_callback に deny を返す (hook.go)。
// stdin は result イベント到達まで開放しておくことで control_response を返せるようにする。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	githubclient "github.com/kishibashi3/agent-hub-bridges/packages/github-client"
	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
	"golang.org/x/sys/unix"
)

// errSubprocessTimeout は SubprocessTimeout によって subprocess がキルされたことを示す sentinel。
// worker.go の handleOne がリトライ判定に使う。context.Canceled (SIGTERM) とは区別される。
var errSubprocessTimeout = errors.New("subprocess timeout")

// subprocessTermGrace は停止・SubprocessTimeout で claude に SIGTERM を送ってから、子孫ごと
// SIGKILL するまでの猶予 (issue #344)。claude は SIGTERM でツールの子を始末して 1〜1.2s で
// 終わる (実測)。agenthubctl bridge stop の猶予 5s に収まるようにする。
// テストから短くできるよう var にしている。
var subprocessTermGrace = 2 * time.Second

// resultExitLimit は result を受け取ってから claude が終わるのを待つ上限 (issue #374)。
// 通常は result から 1s 以内に終わるが、run_in_background のタスクが残っていると claude は
// タスクが終わるまで終わらず、終わると 2 回目のターンを自分で始める。上限を超えたら
// terminateProcessTree で止める。テストから短くできるよう var にしている。
var resultExitLimit = 10 * time.Second

// exitedDrainGrace は result の後に claude が終わったのに stdout が閉じないとき、終わる前に
// 書かれた分を読み切るために待つ時間 (issue #378)。claude の外に切り離された子孫 (setsid 済みの
// シェル等) が stdout を握っていると EOF は来ないので、待ちきったら Wait に進む。
// テストから短くできるよう var にしている。
var exitedDrainGrace = 500 * time.Millisecond

// streamAssistantContent は stream-json の assistant メッセージ内の content block。
// tool_use の blocking 検出に使う。
type streamAssistantContent struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input,omitempty"`
	Text  string          `json:"text,omitempty"` // text block 用 (compact サマリー収集)
	// ToolUseID / IsError は type=="tool_result" block 用 (issue #266: tool_use だけでなく
	// hub 側の成否 (tool_result.is_error) まで確認して SentMessageConfirmed を立てるため)。
	ToolUseID string `json:"tool_use_id,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

// streamAssistantMessage は stream-json の assistant イベントの message フィールド。
type streamAssistantMessage struct {
	Role    string                   `json:"role"`
	Model   string                   `json:"model"` // 実際に応答したモデル名 (issue #242)
	Content []streamAssistantContent `json:"content"`
}

// streamUsage は stream-json の result イベントに含まれる token usage。
type streamUsage struct {
	InputTokens          int `json:"input_tokens"`
	OutputTokens         int `json:"output_tokens"`
	CacheReadInputTokens int `json:"cache_read_input_tokens"`
}

// streamEvent は stream-json の 1 行イベント (extended 版)。
type streamEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	IsError bool   `json:"is_error"`
	Result  string `json:"result"`
	// RequestID / Request は type=="control_request" 用 (issue #345: PreToolUse フックの hook_callback)。
	RequestID string `json:"request_id,omitempty"`
	// SessionID は system/init と result に載る CLI の session id (issue #514)。
	SessionID    string                  `json:"session_id,omitempty"`
	Request      json.RawMessage         `json:"request,omitempty"`
	Message      *streamAssistantMessage `json:"message,omitempty"`
	Usage        *streamUsage            `json:"usage,omitempty"`
	TotalCostUSD *float64                `json:"total_cost_usd,omitempty"`
}

// queryUsage は runner.query() が返す token usage + コスト情報。
// telemetry.emitSpan に渡す。
type queryUsage struct {
	InputTokens          int
	OutputTokens         int
	CacheReadInputTokens int
	TotalCostUSD         *float64
	IsError              bool
	// Model は stream-json の assistant メッセージから抽出した実応答モデル名 (issue #242)。
	// AGENT_HUB_MODEL 未設定で cfg.Model が空でも、ここに実モデル名が乗る。
	// 取得できなかった場合は "" のまま (emitSpan 側で fallback)。
	Model string
	// SentMessageObserved は stream-json 中に Claude が
	// `mcp__agent-hub__send_message` を tool_use したことを検知したかどうか (issue #264)。
	// tool_use はあくまで「Claude が呼び出そうとした」ことしか示さない。hub 側で
	// reject/失敗した場合も tool_use 自体は観測されるため、これ単独では「送信済み」の
	// 確証にならない (issue #266 レビュー指摘)。リトライ/エラー通知の抑止判断には
	// 下記 SentMessageConfirmed を使うこと。
	SentMessageObserved bool
	// SentMessageConfirmed は send_message tool_use に対応する tool_result が
	// is_error=false で返ってきたことまで確認できたかどうか (issue #266)。
	// これが true の場合のみ「hub に確実に送信済み」とみなせる。tool_use は観測できたが
	// tool_result が来る前に subprocess が kill された場合や、tool_result が
	// is_error=true だった場合は false のままになる (= 未確定/失敗 として通常の
	// リトライ・エラー通知フローに進ませる)。
	SentMessageConfirmed bool
	// ConfirmedReplyCausedBy は tool_result が is_error=false で確認できた send_message の
	// input.caused_by 一覧 (caused_by 省略時は "")。SentMessageConfirmed は宛先の inbound を
	// 問わず立つため、リトライ/エラー通知の抑止は repliedTo(処理中の msg.ID) で判定すること
	// (PR #273 レビュー M1: 別 inbound への先回り返信で処理中 inbound の通知が消えるのを防ぐ)。
	ConfirmedReplyCausedBy []string
	// InnerHandledIDs は内側 Claude セッションが先回りで処理した inbound message ID 群
	// (issue #264 方針 A)。以下を tool_result が is_error=false で確認できた場合のみ含める:
	//   - `mcp__agent-hub__send_message` の input.caused_by (= 返信済みの inbound)
	//   - `mcp__agent-hub__mark_as_read` の input.message_id / message_ids (= 既読化済み)
	// handleOne がこれを runner.innerHandled に積み、processMessages が次の GetMessages
	// で同じ ID を skip する (innerhandled.go 参照)。
	InnerHandledIDs []string
	// MarkAllObserved は内側の claude が mark_as_read(all=true) を呼び、deny できていないかどうか。
	// tool_result を待たずに立て (結果を読む前に止められても hub では既読になりうる。claim.go 参照)、
	// フックで deny したら下ろす (立てたままだと残りの便を自分側と誤認して二重に渡す。issue #497)。
	MarkAllObserved bool
	// TerminatedAfterResult は result の後に claude が resultExitLimit 内に終わらず、bridge が
	// 止めたかどうか (issue #395)。claude の中で動いていた作業も止まっているので、handleOne が
	// 依頼主に知らせる。
	TerminatedAfterResult bool
	// ResultReceived は stdout から result イベントを受け取ったかどうか (issue #378)。
	// false (ctx cancel / SubprocessTimeout / result なしの EOF 等) なら query は
	// result の後の待ち (waitAfterResult) を通らない。
	ResultReceived bool
	// CompletionMarkerUUID は永続化タスクの完了マーカー UUID (issue #252)。
	// stdout から [TASK_COMPLETE:$uuid] を検出した場合に設定される。
	// 検出されなかった場合は空文字列。
	CompletionMarkerUUID string
	// ToolUses は tool_result まで観測できた tool_use の記録 (issue #510: child span 用)。
	ToolUses []toolUseRecord
	// SessionID は stream-json の system/init・result から取った CLI の session id (issue #514)。
	SessionID string
	// AssistantReceived は assistant イベントを 1 件以上受け取ったかどうか (issue #514)。
	// false のまま query が失敗したなら、ツールはまだ実行されていないので、fresh でやり直せる。
	AssistantReceived bool
}

// repliedTo は処理中の inbound msgID を caused_by に持つ send_message が
// 成功確認済みかどうかを返す (PR #273 レビュー M1)。
func (u queryUsage) repliedTo(msgID string) bool {
	for _, id := range u.ConfirmedReplyCausedBy {
		if id == msgID {
			return true
		}
	}
	return false
}

// sendMessageToolName は Claude が agent-hub へ返信する際に呼ぶ MCP tool の完全名。
// 部分一致だと将来追加されるツールで誤検知するリスクがあるため完全一致のみを見る
// (Python bridge の issue #92 と同じ方針)。
const sendMessageToolName = "mcp__agent-hub__send_message"

// markAsReadToolName は Claude が agent-hub の inbound を既読化する MCP tool の完全名 (issue #264)。
const markAsReadToolName = "mcp__agent-hub__mark_as_read"

// bridgeSpawnedEnv は bridge が spawn した子プロセスに付与する識別 env (issue #264 方針 B)。
// agent-hub plugin の session-start.sh (agent-hub-plugins-claude#44) はこれが非空かつ "0"
// 以外なら SessionStart オープニング (Monitor 起動 + get_messages 先読み) を発火しない。
const bridgeSpawnedEnv = "AGENT_HUB_BRIDGE=1"

// disableBackgroundTasksEnv は claude の中に background task を立てさせない (issue #395)。
// 付けないと、タイムアウトした foreground の Bash が background に移り (PreToolUse の
// run_in_background の deny をすり抜ける)、result 後に claude ごと止められる。
const disableBackgroundTasksEnv = "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1"

// pendingToolUse は send_message / mark_as_read の tool_use を観測してから tool_result で
// 成否が確定するまでの間、input から抜き出した inbound ID を保持する (issue #264)。
type pendingToolUse struct {
	name string   // sendMessageToolName / markAsReadToolName
	ids  []string // send_message: [caused_by] / mark_as_read: message_id + message_ids
}

// warnUnexpectedAgentHubTool は、末尾が send_message / mark_as_read なのに期待する完全名と
// 異なる tool (例: plugin 同梱サーバー経由の `mcp__plugin_agent-hub-plugin_agent-hub__send_message`)
// を観測したら warn を出す。これらは #266 / #264 の判定に掛からず素通りするため、
// 少なくとも観測可能にしておく (PR #273 レビュー M2)。
func warnUnexpectedAgentHubTool(name string) {
	if name == sendMessageToolName || name == markAsReadToolName {
		return
	}
	if strings.HasPrefix(name, "mcp__") &&
		(strings.HasSuffix(name, "__send_message") || strings.HasSuffix(name, "__mark_as_read")) {
		slog.Warn("runner: agent-hub-like tool called under unexpected name — "+
			"not tracked by send confirmation (#266) / inner-handled guard (#264)",
			"tool", name)
	}
}

// anyNotDenied は deny していない mark_as_read(all=true) があるかを返す (issue #497)。
func anyNotDenied(markAll map[string]bool) bool {
	for _, denied := range markAll {
		if !denied {
			return true
		}
	}
	return false
}

// extractInboundIDs は tool_use input から inbound message ID 群を抜き出す。
// send_message: caused_by (空なら nil)。mark_as_read: message_id + message_ids。
// all=true は ID を特定できないため空。hub 側で既読になるので以後の GetMessages には
// 返らないが、processMessages が取得済みのバッチ残り (msgs[i+1:]) と limit 復帰時の
// deferred は既に手元にあるため guard に掛からず dispatch される (PR #273 レビュー M3)。
// 内側が caused_by 付きで返信していればそちらで skip されるので、二重応答になるのは
// caused_by なしで返信した場合に限られる。
func extractInboundIDs(name string, raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	switch name {
	case sendMessageToolName:
		var in struct {
			CausedBy string `json:"caused_by"`
		}
		if err := json.Unmarshal(raw, &in); err != nil || in.CausedBy == "" {
			return nil
		}
		return []string{in.CausedBy}
	case markAsReadToolName:
		var in struct {
			MessageID  string   `json:"message_id"`
			MessageIDs []string `json:"message_ids"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil
		}
		var ids []string
		if in.MessageID != "" {
			ids = append(ids, in.MessageID)
		}
		for _, id := range in.MessageIDs {
			if id != "" {
				ids = append(ids, id)
			}
		}
		return ids
	}
	return nil
}

// claudeRunner は Claude CLI subprocess の設定を保持する。
// on-demand モードでは subprocess はフィールドとして保持せず、
// query()/compact() が呼ばれるたびに新しい subprocess を spawn する。
// 状態を持たないため、複数の hub session をまたいで単一インスタンスを共有できる。
type claudeRunner struct {
	cfg           *config
	mcpConfigPath string
	// iatMgr は GitHub App IAT manager。GITHUB_APP_* が未設定の場合は nil (PAT fallback)。
	iatMgr *githubclient.IATManager
	// autoReply は auto エラー返信の送信元別 cooldown (issue #267)。nil = 制限なし。
	autoReply *autoReplyLimiter
	// innerHandled は内側 Claude セッションが先回りで返信/既読化した inbound ID 集合 (issue #264)。
	// nil = guard なし (テスト)。reconnect をまたいで共有する。
	innerHandled *innerHandledSet
	// claims は自分側で付けた既読を覚える (claim.go)。
	claims claimTracker
	// lastUsedModel は前回の query で実際に使われたモデル名 (issue #463)。
	// 初回は "" で、query 実行後に stream-json から取得したモデル名が入る。
	// footer 生成時に cfg.Model よりこちらを優先することで、実際のモデル名を反映する。
	lastUsedModel string
	// rootStore は段 3 (issue #341) の root → sessionEntry 対応表。段 3 以外では nil。
	// claude2 は resume 自体が無いため、SessionID は常に空で、累積 token の記録のみに使う。
	rootStore *rootSessionStore
	// currentRootResult は段 3 で現在処理中のメッセージの root session 情報。
	currentRootResult *rootSessionResult
	// lastUsage は最後に query() で得られた usage。段 3 の対応表更新で使う。
	lastUsage queryUsage
}

// newClaudeRunner は claudeRunner を生成する。
// GITHUB_APP_ID / GITHUB_APP_PRIVATE_KEY / GITHUB_APP_INSTALLATION_ID が
// 全て設定されていれば IAT manager を初期化する (issue #73)。
func newClaudeRunner(cfg *config, mcpConfigPath string) *claudeRunner {
	mgr, err := githubclient.NewIATManagerFromEnv()
	if err != nil {
		slog.Warn("runner: GitHub App IAT init failed, falling back to default gh auth", "err", err)
		mgr = nil
	}
	if mgr != nil {
		slog.Info("runner: GitHub App IAT mode enabled")
	}
	r := &claudeRunner{
		cfg:           cfg,
		mcpConfigPath: mcpConfigPath,
		iatMgr:        mgr,
		autoReply:     newAutoReplyLimiter(autoReplyCooldown),
		innerHandled:  newInnerHandledSet(),
	}
	// issue #341: 段 3 の場合は rootSessionStore を読み込む
	if cfg.ContextStage == contextStageRoot {
		r.rootStore = loadRootSessionStore(cfg.Participant, cfg.Tenant)
	}
	return r
}

// restart は on-demand モードでは no-op。
// CommandRouter の /restart ハンドラから呼ばれる。
// on-demand では「再起動すべき持続 subprocess」が存在しないため何もしない。
// 文脈は 1 通ごとにゼロなので、作り直して失う会話状態も無い (issue #406)。
func (r *claudeRunner) restart(_ context.Context) error {
	slog.Info("runner: /restart — on-demand mode, no persistent subprocess to restart")
	return nil
}

// query は user prompt を Claude に送り、result イベントまで待つ。
// メッセージ受信ごとに新しい subprocess を spawn し、完了後に終了させる (on-demand)。
// Python の ClaudeSDKClient.query(prompt, session_id=msg.sender) に相当。
// 戻り値の queryUsage は telemetry.emitSpan に渡す (issue #267)。
// sessionID は stdin の user message に載せるだけで、CLI は会話の復元に使わない。
// resumeSessionID が空でなければ --resume で CLI の session を引き継ぐ (issue #514)。
func (r *claudeRunner) query(ctx context.Context, prompt, sessionID, resumeSessionID string, tracker *activityTracker) (queryUsage, error) {
	// SubprocessTimeout の適用
	queryCtx := ctx
	if r.cfg.SubprocessTimeout > 0 {
		var cancel context.CancelFunc
		queryCtx, cancel = context.WithTimeout(ctx, r.cfg.SubprocessTimeout)
		defer cancel()
	}

	runID := newEngineRunID(r.cfg.Participant)
	cmd, stdinPipe, scanner, err := r.spawnSubprocess(queryCtx, runID, resumeSessionID)
	if err != nil {
		return queryUsage{IsError: true}, err
	}
	// issue #377: どの return も cmd.Wait() の後なので、engine が終わってから回収する
	defer reapLeftovers(runID, r.cfg.ReapLeftovers)
	pid := cmd.Process.Pid
	slog.Info("runner: Claude subprocess started (on-demand)", "pid", pid, "session_id", sessionID)

	// initialize control_request (Python SDK: query.py と同一フォーマット)。
	// blocking command 阻止の PreToolUse フックをここで登録する (issue #345)。
	reqID := fmt.Sprintf("req_1_%d", time.Now().UnixNano())
	if err := writeJSON(stdinPipe, map[string]any{
		"type":       "control_request",
		"request_id": reqID,
		"request":    initializeRequest(true),
	}); err != nil {
		stdinPipe.Close()
		_ = cmd.Wait()
		return queryUsage{IsError: true}, fmt.Errorf("runner: write initialize: %w", err)
	}

	// user message (Python SDK: client.py と同一フォーマット)
	if err := writeJSON(stdinPipe, map[string]any{
		"type":               "user",
		"session_id":         sessionID,
		"message":            map[string]any{"role": "user", "content": prompt},
		"parent_tool_use_id": nil,
	}); err != nil {
		stdinPipe.Close()
		_ = cmd.Wait()
		return queryUsage{IsError: true}, fmt.Errorf("runner: write user message: %w", err)
	}

	// stdin は result イベントまで開放する (hook_callback に control_response を返すため)
	usage, resultErr := readUntilResult(queryCtx, scanner, stdinPipe, tracker, false)
	if usage.MarkAllObserved {
		r.claims.markAllCount.Add(1)
	}

	// EOF を送って subprocess を自然終了させる
	stdinPipe.Close()
	var waitErr error
	if usage.ResultReceived {
		usage.TerminatedAfterResult, waitErr = waitAfterResult(cmd, scanner, resultExitLimit)
	} else {
		// result を受け取っていない (ctx cancel / SubprocessTimeout なら cmd.Cancel で止めている
		// 最中) ので、result の後の待ち・ログは通さない (issue #378)
		waitErr = cmd.Wait()
	}
	if waitErr != nil {
		slog.Debug("runner: subprocess exited with error", "pid", pid, "err", waitErr)
	}
	slog.Info("runner: Claude subprocess finished (on-demand)", "pid", pid)
	if resultErr != nil {
		// queryCtx がタイムアウト/キャンセルされて subprocess がキルされた場合、
		// readUntilResult の ctx.Done() チェックは scanner.Scan() ブロック中には
		// 効かないため EOF エラーとして返ってくる。実態を明示する。
		if queryCtx.Err() != nil {
			if errors.Is(queryCtx.Err(), context.DeadlineExceeded) {
				resultErr = fmt.Errorf("claude subprocess killed (SubprocessTimeout=%s): %w",
					r.cfg.SubprocessTimeout, errSubprocessTimeout)
			} else {
				resultErr = fmt.Errorf("claude subprocess killed (SubprocessTimeout=%s): %w",
					r.cfg.SubprocessTimeout, queryCtx.Err())
			}
		} else if waitErr != nil {
			resultErr = fmt.Errorf("%w (subprocess exit: %v)", resultErr, waitErr)
		}
		usage.IsError = true
	}
	// issue #463: 実際に使われたモデル名を保存し、次回以降の footer 生成で使う
	if usage.Model != "" {
		r.lastUsedModel = usage.Model
	}
	// issue #341: 段 3 の対応表更新のため、usage を記録する
	r.lastUsage = usage
	return usage, resultErr
}

// compact は /compact を Claude に送り、サマリーテキストを収集して返す。
// Python の IdleCompactWatchdog._run_compact_and_archive 内の client.query("/compact") に相当。
// on-demand: 専用の subprocess を spawn する。
func (r *claudeRunner) compact(ctx context.Context) (string, error) {
	runID := newEngineRunID(r.cfg.Participant)
	cmd, stdinPipe, scanner, err := r.spawnSubprocess(ctx, runID, "")
	if err != nil {
		return "", err
	}
	// issue #377: どの return も cmd.Wait() の後なので、engine が終わってから回収する
	defer reapLeftovers(runID, r.cfg.ReapLeftovers)
	pid := cmd.Process.Pid
	slog.Info("runner: compact subprocess started (on-demand)", "pid", pid)

	reqID := fmt.Sprintf("req_compact_%d", time.Now().UnixNano())
	if err := writeJSON(stdinPipe, map[string]any{
		"type":       "control_request",
		"request_id": reqID,
		"request":    map[string]any{"subtype": "initialize"},
	}); err != nil {
		stdinPipe.Close()
		_ = cmd.Wait()
		return "", fmt.Errorf("runner: compact write initialize: %w", err)
	}
	if err := writeJSON(stdinPipe, map[string]any{
		"type":               "user",
		"session_id":         "_compact_",
		"message":            map[string]any{"role": "user", "content": "/compact"},
		"parent_tool_use_id": nil,
	}); err != nil {
		stdinPipe.Close()
		_ = cmd.Wait()
		return "", fmt.Errorf("runner: compact write message: %w", err)
	}
	// compact はフックを登録しない (control_response を返す必要がない) ので stdin を即時 close する
	stdinPipe.Close()

	summary, resultErr := readUntilResultWithSummary(ctx, scanner)
	if err := cmd.Wait(); err != nil {
		slog.Debug("runner: compact subprocess exited", "pid", pid, "err", err)
	}
	slog.Info("runner: compact subprocess finished (on-demand)", "pid", pid)
	return summary, resultErr
}

// spawnSubprocess は claude subprocess を起動して stdin/stdout を返す。
// 呼び出し元が stdinPipe.Close() と cmd.Wait() を担当する。
// runID は便ごとの印 (issue #377)。engine とツールの子に engineRunEnv として渡す。
// resumeSessionID は引き継ぐ CLI の session id (空なら新しい session。issue #514)。
func (r *claudeRunner) spawnSubprocess(ctx context.Context, runID, resumeSessionID string) (*exec.Cmd, io.WriteCloser, *bufio.Scanner, error) {
	args := r.buildArgs(resumeSessionID)
	cmd := exec.CommandContext(ctx, r.cfg.ClaudeCLI, args...)
	cmd.Dir = r.cfg.Workdir
	cmd.Stderr = os.Stderr
	// issue #344: 停止・SubprocessTimeout で ctx が終わったら、SIGKILL ではなく SIGTERM を送って
	// claude 自身にツールの子 (setsid 済みのシェルや run_in_background のもの) を始末させる。
	// 猶予内に終わらなければ子孫ごと SIGKILL する (proctree.go)。
	cmd.SysProcAttr = newProcessGroupAttr()
	cmd.Cancel = func() error { return terminateProcessTree(cmd.Process, subprocessTermGrace) }
	// tree kill の後も stdout が閉じない場合に備えた Wait の上限。tree kill より先に Go 側の
	// Process.Kill (claude だけの SIGKILL) が走らないよう、猶予より長くとる。
	cmd.WaitDelay = subprocessTermGrace + time.Second

	// GitHub App IAT モード (issue #73): IAT manager が設定されていれば GH_TOKEN を注入する。
	// gh CLI は GH_TOKEN を GITHUB_TOKEN より優先して使うため、これで bot identity になる。
	// GITHUB_APP_* は子プロセスに渡さない（秘密鍵漏洩防止）。
	env := os.Environ()
	if r.iatMgr != nil {
		tok, err := r.iatMgr.GetToken(ctx)
		if err != nil {
			slog.Warn("runner: IAT fetch failed, falling back to default gh auth", "err", err)
		} else {
			env = append(filteredEnv(), "GH_TOKEN="+tok)
		}
	}
	// #545 R1-b: --gh-read-token-file が on なら、GH_TOKEN を読み取り専用の鍵に差し替える。
	env = applyGHRead(env, r.cfg.GHReadTokenFile, r.cfg.GHReadConfigDir)
	// issue #395: ターンを越える処理を detach で切り離せるよう、置き場と依頼を渡す。
	env = append(env, r.detachEnv(ctx)...)
	// issue #264 方針 B: IAT あり/なし両経路で AGENT_HUB_BRIDGE=1 を付与し、plugin の
	// SessionStart オープニング (get_messages 先読み) を bridge 配下では発火させない。
	// 末尾に append するので、親環境に同名の値があっても子プロセスではこちらが優先される。
	cmd.Env = append(env, bridgeSpawnedEnv)
	// issue #395: claude の中に background task を立てさせない。立つと result 後に claude ごと止められ、
	// 作業が黙って消える (タイムアウトした foreground の Bash も background に移らず、タイムアウトとして返る)。
	cmd.Env = append(cmd.Env, disableBackgroundTasksEnv)
	// issue #377: 便ごとの印。engine が終わった後、これを持って残っているものを reapLeftovers が探す。
	// 親環境の同名の値 (bridge が bridge の中で起動された場合等) は消してから付ける。
	cmd.Env = append(envWithout(cmd.Env, engineRunEnv), engineRunEnvEntry(runID))

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("runner: stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		stdinPipe.Close()
		return nil, nil, nil, fmt.Errorf("runner: stdout pipe: %w", err)
	}
	if err := startProcess(cmd); err != nil {
		stdinPipe.Close()
		return nil, nil, nil, fmt.Errorf("runner: start subprocess: %w", err)
	}
	// issue #299: AGENT_HUB_SCANNER_BUFFER_SIZE (#231) を使う。上限を超えた行は読み捨てて続行する。
	scanner := newStreamScanner(stdoutPipe, r.cfg.ScannerBufferSize)
	return cmd, stdinPipe, scanner, nil
}

// terminateProcessTree は p に SIGTERM を送り、grace 経っても終わっていなければ子孫ごと
// SIGKILL する (issue #344)。exec.Cmd.Cancel から呼ばれる。SIGTERM の送信結果を返す。
func terminateProcessTree(p *os.Process, grace time.Duration) error {
	err := p.Signal(syscall.SIGTERM)
	if errors.Is(err, os.ErrProcessDone) {
		return err
	}
	time.AfterFunc(grace, func() {
		// Wait 済みなら ErrProcessDone になる (pid の再利用先を kill しない)
		if p.Signal(syscall.Signal(0)) != nil {
			return
		}
		slog.Warn("runner: Claude subprocess did not exit after SIGTERM, killing process tree",
			"pid", p.Pid, "grace", grace)
		_ = killProcessTree(p.Pid)
	})
	return err
}

// waitAfterResult は result の後に claude が終わるのを limit まで待ち、cmd.Wait() の結果を返す
// (issue #374)。待っている間も stdout を読み続け (パイプが詰まって CLI の書き込みが止まらない
// ように)、result の後に出てきたイベントは Warn でログに残す。limit を超えたら
// terminateProcessTree で止める。result を受け取った後にだけ呼ぶこと (issue #378)。
//
// 待つのは stdout の EOF ではなく claude 本体の終了 (issue #378)。claude の外に切り離された
// 子孫が stdout を握っていると EOF は来ないが、claude が終わっていれば上限を待たずに戻る。
//
// terminated は上限を超えて止めたかどうか (issue #395: 止めたことを依頼主に知らせるため)。
func waitAfterResult(cmd *exec.Cmd, scanner *bufio.Scanner, limit time.Duration) (terminated bool, err error) {
	pid := cmd.Process.Pid
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		drainAfterResult(scanner, pid)
	}()
	exited := make(chan struct{})
	// waiting は下の cmd.Wait() の前に閉じる。Wait が reap した後の waitid は ECHILD で
	// 戻るので、それを失敗としてログに出さないようにする。
	waiting := make(chan struct{})
	go func() {
		if err := waitExitedFunc(pid); err != nil {
			// exited を閉じない。drain と上限 (timer) だけで待つ (issue #383)
			select {
			case <-waiting:
				return
			default:
			}
			slog.Warn("runner: cannot wait for Claude subprocess exit, waiting for stdout EOF or limit",
				"pid", pid, "err", err)
			return
		}
		close(exited)
	}()

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-drained:
	case <-exited:
		waitDrainedAfterExit(drained, pid)
	case <-timer.C:
		terminated = true
		slog.Warn("runner: Claude subprocess did not exit after result, terminating "+
			"(background task left running? issue #374)",
			"pid", pid, "limit", limit)
		_ = terminateProcessTree(cmd.Process, subprocessTermGrace)
		// 止める間に出たイベントもログに残せるよう、stdout の EOF か claude の終了をしばらく待つ
		select {
		case <-drained:
		case <-exited:
			waitDrainedAfterExit(drained, pid)
		case <-time.After(subprocessTermGrace + time.Second):
		}
	}
	// Wait は claude の終了後に stdout を閉じるので、drain も抜ける。drain が抜けるのを
	// 待ってから戻り、query の後に after-result の Warn が出ないようにする。
	close(waiting)
	err = cmd.Wait()
	<-drained
	return terminated, err
}

// waitDrainedAfterExit は claude の終了後、stdout の EOF を exitedDrainGrace まで待つ
// (issue #378)。EOF が来なければ子孫が stdout を握っているので、claude のプロセスグループに
// 残っている子孫を SIGKILL する (issue #383)。claude はまだ reap していない (Wait 前) ので、
// pgid が別のグループに再利用されていることはない。setsid 等でグループの外に出た子孫には届かない。
func waitDrainedAfterExit(drained <-chan struct{}, pid int) {
	select {
	case <-drained:
	case <-time.After(exitedDrainGrace):
		slog.Warn("runner: Claude subprocess exited but its stdout is still open, "+
			"killing its process group (held by a descendant? issue #378, #383)", "pid", pid)
		_ = unix.Kill(-pid, unix.SIGKILL)
	}
}

// waitExitedFunc は waitAfterResult が claude の終了を待つ関数。テストから waitid の失敗を
// 再現できるよう var にしている。
var waitExitedFunc = waitExited

// waitExited は pid の子プロセスが終わるまでブロックする。reap はしない (WNOWAIT) ので、
// 終了ステータスは後の cmd.Wait() で受け取れる (issue #378)。待てなければ (ECHILD / EPERM /
// seccomp による ENOSYS 等) そのエラーを返す (issue #383)。
func waitExited(pid int) error {
	for {
		err := unix.Waitid(unix.P_PID, pid, &unix.Siginfo{}, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err
		}
	}
}

// drainAfterResult は result の後の stdout を EOF まで読み、出てきたイベントを Warn でログに
// 残す (issue #374)。bridge はこれらを処理しない。2 回目のターンでツールを使っていれば、
// bridge の知らないところで送信等が起きているので、ツール名も残す。
func drainAfterResult(scanner *bufio.Scanner, pid int) {
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		var ev streamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			slog.Warn("runner: unparsable output after result (issue #374)",
				"pid", pid, "line", truncate(line, 120))
			continue
		}
		var tools []string
		if ev.Message != nil {
			for _, block := range ev.Message.Content {
				if block.Type == "tool_use" {
					tools = append(tools, block.Name)
				}
			}
		}
		slog.Warn("runner: event after result — not handled by bridge (issue #374)",
			"pid", pid, "type", ev.Type, "subtype", ev.Subtype, "tools", tools)
	}
}

// filteredEnv は os.Environ() から GITHUB_APP_* を除いた環境変数スライスを返す。
// IAT 注入時に秘密鍵等が子プロセスに漏洩しないようにする。
func filteredEnv() []string {
	raw := os.Environ()
	filtered := make([]string, 0, len(raw))
	for _, kv := range raw {
		if strings.HasPrefix(kv, "GITHUB_APP_") {
			continue
		}
		filtered = append(filtered, kv)
	}
	return filtered
}

// writeJSON は v を JSON としてエンコードして w に書き込む。
func writeJSON(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("json marshal: %w", err)
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}

// readUntilResult は stdout の stream-json を読んで result イベントまで待つ。
// stdinWriter: CLI からの control_request (hook_callback 等) への control_response に使う
// (result 受信まで開放しておくこと)。
// isCompact=true のとき tool_use の観測をスキップする。
// 戻り値の queryUsage は result イベントから取得した token usage / コスト (issue #267)。
func readUntilResult(ctx context.Context, scanner *bufio.Scanner, stdinWriter io.Writer, tracker *activityTracker, isCompact bool) (queryUsage, error) {
	var usage queryUsage
	var resultErr error
	// pending は send_message / mark_as_read の tool_use を観測した際の tool_use_id →
	// 抜き出した inbound ID 群 (issue #266 / #264)。後続の "user" イベントに含まれる
	// 対応する tool_result (is_error) を突き合わせて usage.SentMessageConfirmed と
	// usage.InnerHandledIDs を確定させるために保持する。
	pending := map[string]pendingToolUse{}
	// markAll は mark_as_read(all=true) の tool_use_id → deny したか (issue #497)。
	// assistant イベントとフックのどちらが先に届いてもよいように、両方をここに書く。
	markAll := map[string]bool{}
	// rc は Stop フックで処理中の依頼への返信を確かめる (issue #393)。ctx に依頼が無ければ常に許可。
	rc := newReplyCheck(ctx)
	// tools は child span 用に全 tool_use の所要時間を測る (issue #510)。
	var tools toolTracker

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return usage, ctx.Err()
		default:
		}

		line := scanner.Text()
		if line == "" {
			continue
		}

		// issue #252: 永続化タスクの完了マーカーを検出（feature flag が有効の場合のみ）
		if enableCompletionMarker() {
			if completionUUID, ok := agenthub.ExtractCompletionUUID(line); ok {
				usage.CompletionMarkerUUID = completionUUID
				slog.Info("runner: persistent task completion marker detected",
					"uuid", completionUUID)
			}
		}

		var ev streamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			slog.Debug("runner: stream-json parse skip", "line", truncate(line, 120))
			continue
		}

		slog.Debug("runner: stream-json event", "type", ev.Type, "subtype", ev.Subtype)
		if !isCompact {
			tools.observe(ev, time.Now(), &usage.ToolUses)
		}

		// issue #345: control_request (PreToolUse の hook_callback 等) には必ず応答する。
		// 応答しないと CLI はツール実行を止めたまま待ち続ける。
		if ev.Type == "control_request" {
			if id := handleControlRequest(stdinWriter, ev.RequestID, ev.Request, func(active bool) map[string]any {
				return rc.stopHookOutput(usage.InnerHandledIDs, active)
			}); id != "" {
				markAll[id] = true
				usage.MarkAllObserved = anyNotDenied(markAll)
			}
			continue
		}

		// issue #514: 継続ターンの --resume に渡す session id
		if (ev.Type == "system" && ev.Subtype == "init") || ev.Type == "result" {
			if ev.SessionID != "" {
				usage.SessionID = ev.SessionID
			}
		}

		if ev.Type == "assistant" {
			usage.AssistantReceived = true
			// activity tracking: Claude が応答を生成中
			if tracker != nil {
				tracker.markActive()
			}
			// issue #242: 実際に応答したモデル名を capture する。
			// AGENT_HUB_MODEL 未設定 (cfg.Model 空) でも、ここで実モデル名が取れる。
			// 複数の assistant イベントが流れるが model は同一なので最後の値で上書きしてよい。
			if ev.Message != nil && ev.Message.Model != "" {
				usage.Model = ev.Message.Model
			}
			// send_message tool_use 検知 (issue #264)。
			// issue #264: result イベント到達前に subprocess が timeout kill されても、
			// ここまでの stdout は既に読めているため「応答が hub に送信済みかもしれない」
			// ことを handleOne 側へ伝えられる。
			if !isCompact && ev.Message != nil {
				for _, block := range ev.Message.Content {
					if block.Type != "tool_use" {
						continue
					}
					if block.Name == sendMessageToolName {
						usage.SentMessageObserved = true
					}
					warnUnexpectedAgentHubTool(block.Name)
					if isMarkAllAsRead(block.Name, block.Input) {
						if _, seen := markAll[block.ID]; !seen {
							markAll[block.ID] = false
						}
						usage.MarkAllObserved = anyNotDenied(markAll)
					}
					if block.Name == sendMessageToolName || block.Name == markAsReadToolName {
						pending[block.ID] = pendingToolUse{
							name: block.Name,
							ids:  extractInboundIDs(block.Name, block.Input),
						}
					}
				}
			}
		}

		// issue #266: send_message tool_use に対応する tool_result を確認して
		// SentMessageConfirmed を確定させる。CLI は実行した tool_use の結果を
		// "user" role のイベントとして stdout に折り返す。tool_use が観測できても
		// hub 側が reject/失敗していれば is_error=true の tool_result が返るため、
		// tool_use の観測だけで「送信済み」とみなすのは不十分 (レビュー指摘)。
		//
		// issue #264: mark_as_read も同様に tool_result 成功時のみ、input から抜き出した
		// inbound ID を usage.InnerHandledIDs に積む (失敗した呼び出しは hub 側に効いて
		// いないので skip 対象にしない)。
		if ev.Type == "user" && len(pending) > 0 && ev.Message != nil {
			for _, block := range ev.Message.Content {
				if block.Type != "tool_result" {
					continue
				}
				p, ok := pending[block.ToolUseID]
				if !ok {
					continue
				}
				delete(pending, block.ToolUseID)
				if block.IsError {
					if p.name == sendMessageToolName {
						slog.Warn("runner: send_message tool_result reported failure — "+
							"not treating as sent (issue #266)",
							"tool_use_id", block.ToolUseID)
					}
					continue
				}
				if p.name == sendMessageToolName {
					usage.SentMessageConfirmed = true
					causedBy := ""
					if len(p.ids) > 0 {
						causedBy = p.ids[0]
					}
					usage.ConfirmedReplyCausedBy = append(usage.ConfirmedReplyCausedBy, causedBy)
				}
				usage.InnerHandledIDs = append(usage.InnerHandledIDs, p.ids...)
			}
		}

		if ev.Type == "result" {
			usage.ResultReceived = true
			// issue #267: result イベントから token usage / コストを capture する
			if ev.Usage != nil {
				usage.InputTokens = ev.Usage.InputTokens
				usage.OutputTokens = ev.Usage.OutputTokens
				usage.CacheReadInputTokens = ev.Usage.CacheReadInputTokens
			}
			usage.TotalCostUSD = ev.TotalCostUSD
			if ev.IsError {
				usage.IsError = true
				resultErr = fmt.Errorf("claude result error (subtype=%s): %s",
					ev.Subtype, truncate(ev.Result, 300))
			}
			break
		}
	}

	if scanErr := scanner.Err(); scanErr != nil {
		slog.Warn("runner: stream-json scan error", "err", scanErr)
		return usage, scanErr
	}
	// subprocess がクラッシュ等で result イベントを送出せずに終了した場合をエラーとして扱う
	// (ctx キャンセルで subprocess がキルされた場合も含む — 呼び出し元で queryCtx.Err() を確認して補強する)
	if !usage.ResultReceived {
		return usage, fmt.Errorf("claude subprocess exited without result event (EOF — crash or premature exit)")
	}
	return usage, resultErr
}

// readUntilResultWithSummary は compact 用: assistant の text block からサマリーを収集する。
func readUntilResultWithSummary(ctx context.Context, scanner *bufio.Scanner) (string, error) {
	var summaryParts []string
	var resultErr error

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}

		line := scanner.Text()
		if line == "" {
			continue
		}

		var ev streamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}

		if ev.Type == "assistant" && ev.Message != nil {
			for _, block := range ev.Message.Content {
				if block.Type == "text" && block.Text != "" {
					summaryParts = append(summaryParts, block.Text)
				}
			}
		}

		if ev.Type == "result" {
			if ev.IsError {
				resultErr = fmt.Errorf("compact result error (subtype=%s): %s",
					ev.Subtype, truncate(ev.Result, 300))
			}
			break
		}
	}

	if scanErr := scanner.Err(); scanErr != nil {
		slog.Warn("runner: compact scan error", "err", scanErr)
	}
	return strings.Join(summaryParts, "\n\n"), resultErr
}

// buildArgs は claude CLI の引数リストを組み立てる。
func (r *claudeRunner) buildArgs(resumeSessionID string) []string {
	args := []string{
		"--output-format", "stream-json",
		"--verbose",
		"--input-format", "stream-json",
		"--permission-mode", "bypassPermissions",
		"--mcp-config", r.mcpConfigPath,
	}
	if r.cfg.Model != "" {
		args = append(args, "--model", r.cfg.Model)
	}
	for _, dir := range r.cfg.AddDirs {
		args = append(args, "--add-dir", dir)
	}
	if resumeSessionID != "" {
		// = でつなぐ。別の引数にすると、- で始まる値が option として読まれうる (issue #517)
		args = append(args, "--resume="+resumeSessionID)
	}
	return args
}

// inboundKey は ctx に処理中の依頼 (セッションと message ID) を載せるキー (issue #395)。
type inboundKey struct{}

type inboundInfo struct {
	Session  string
	CausedBy string
}

// withInbound は処理中の依頼を ctx に載せる。spawnSubprocess が detach 用の env に使う。
func withInbound(ctx context.Context, session, causedBy string) context.Context {
	return context.WithValue(ctx, inboundKey{}, inboundInfo{Session: session, CausedBy: causedBy})
}

// detachEnv は claude に渡す detach 用の env を返す (issue #395)。
// detach の置き場・依頼は分かるときだけ付ける。
func (r *claudeRunner) detachEnv(ctx context.Context) []string {
	if r.cfg.DetachDir == "" {
		return nil
	}
	var env []string
	if exe, err := os.Executable(); err == nil {
		env = append(env, detachBinEnv+"="+exe)
	}
	env = append(env, detachDirEnv+"="+r.cfg.DetachDir)
	if in, ok := ctx.Value(inboundKey{}).(inboundInfo); ok {
		env = append(env, detachSessionEnv+"="+in.Session, detachCausedByEnv+"="+in.CausedBy)
	}
	return env
}
