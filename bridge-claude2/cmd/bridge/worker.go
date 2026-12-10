// worker.go — Bridge worker main loop (Python: worker.py の直訳)
//
// runWorker: bridge のメインエントリポイント。cursor / journal / tracker / gap_tracker を
//
//	初期化して runHubSession を reconnect ループで回す。
//	claudeRunner は状態を持たない (on-demand) ため reconnect をまたいで単一インスタンスを共有する。
//
// runHubSession: 1 回ぶんの hub session を最後まで走らせる。
//
//	journal replay → startup catchup → SSE push 駆動ループ (CommandRouter + handleOne)
//	SSE SubscribeInbox で is_online=true を維持し、push 受信時のみ GetMessages を発火する (issue #218)。
//	SIGTERM 受信時は SSE ループ内で runGracefulDrain() を呼んでから exit する (issue #178)。
//	safety-net poll / heartbeat: SSE が silently dead の場合も定期的に GetMessages を呼ぶ (issue #234)。
//	poll が失敗 → get_messages エラー → runWorker の reconnect ループが起動する。
//
// startupCatchup: bridge 起動時に未読メッセージを処理する (issue #98)。
//
// handleOne: message 1 件を Claude に流して応答を待つ。
//
//	claude subprocess は on-demand で spawn/exit する。
//
// journalledSend: journal write → hub.SendMessage → journal delete の順で送信を永続化する。
//
// replayJournal: 起動時に pending journal entries を replay する (issue #183)。
//
// runGracefulDrain: SIGTERM 時の graceful drain (issue #178)。
//
//	compact → 未処理メッセージ確認 → メッセージがあれば処理 → exit。
//	active session (client が生きている) 内で呼ぶことで final poll が可能になる。
//	idle compact watchdog は on-demand bridge では不要なため削除済み (issue #179)。
//
// limit 休眠 (issue #268): handleOne が limitReachedError を返したら processMessages が
//
//	limitSleeper に状態を入れ、SSE ループは reset 時刻まで GetMessages を呼ばずに待つ
//	(limit.go 参照)。復帰後は deferred → hub 未読の順に処理する。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

const (
	defaultReconnectBackoffS = 5.0
	maxRetriesEnv            = "AGENT_HUB_BRIDGE_MAX_RETRIES"
	defaultMaxRetries        = 10
)

// safety-net poll 兼 heartbeat の設定 (issue #234)
const (
	// inboxPollIntervalEnv は safety-net poll 間隔を秒数で指定する環境変数。
	// Python SDK の AGENT_HUB_INBOX_POLL_INTERVAL_S と同名で統一。
	inboxPollIntervalEnv     = "AGENT_HUB_INBOX_POLL_INTERVAL_S"
	defaultInboxPollInterval = 30 * time.Second
)

// errIdleTimeout は warm idle タイムアウトによる正常終了を示す sentinel error (issue #483)。
// runHubSession がこのエラーを返した場合、runWorker は reconnecting せずに終了する。
var errIdleTimeout = errors.New("idle timeout reached")

// resetIdleTimer はアイドルタイマーをリセットする (issue #453)。
// timer が nil の場合は何もしない。メッセージ処理後に呼び出す。
func resetIdleTimer(timer *time.Timer, timeout time.Duration) {
	if timer != nil {
		if !timer.Stop() {
			// タイマーが既に発火していた場合、チャネルから値を読み捨てる
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(timeout)
	}
}

// runWorker はブリッジの outer loop。
// Python の run_worker() + run_with_reconnect() に相当。
// cursor / journal / tracker / gap_tracker を
// outer loop をまたいで共有する (= reconnect 後も状態を持ち越す)。
//
// claudeRunner は on-demand モードのため状態を持たず、
// runnerHolder ではなく単一インスタンスを複数 hub session をまたいで再利用する。
//
// SIGTERM 受信時の graceful drain は runHubSession 内の polling loop で実施する (issue #178)。
// idle compact watchdog は on-demand bridge では不要なため削除済み (issue #179)。
func runWorker(ctx context.Context, cfg *config, mcpConfigPath string) {
	// issue #288: tenant 指定時は記録ファイル名に tenant を入れる。旧ファイルがあれば引き継ぐ。
	migrateStateFiles(cfg)

	// reconnect をまたいで共有する state
	cursor := loadCursor(cfg.stateKey())
	journal := newJournal(cfg.JournalDir, cfg.stateKey())
	tracker := &activityTracker{}
	gapTracker := &messageGapTracker{}
	// issue #268: limit 休眠状態。reconnect をまたいで休眠と deferred を引き継ぐ。
	// issue #271: deferred はファイルにも記録する。前回プロセスが休眠中に落ちていれば
	// その deferred (MarkAsRead 済み・未処理) を WARN で出す。
	sleeper := &limitSleeper{store: newDeferredStore(cfg.JournalDir, cfg.stateKey())}
	warnLostDeferred(sleeper.store)

	// on-demand モード: runner は状態を持たないため単一インスタンスを使い回す。
	// Python の ClaudeSDKClient と違い、subprocess はフィールドに保持しない。
	runner := newClaudeRunner(cfg, mcpConfigPath)

	// circuit breaker (issue #82)
	maxRetries := cfg.MaxRetries // 0 = unlimited
	consecutiveFailures := 0

	for {
		select {
		case <-ctx.Done():
			// active session 開始前に SIGTERM → drain 対象の client がないためそのまま exit
			slog.Info("runWorker: shutting down (no active session)")
			return
		default:
		}

		// hub セッション開始
		newCursor, established, err := runHubSession(
			ctx, cfg, mcpConfigPath,
			runner, cursor, tracker, gapTracker, journal, sleeper,
		)
		cursor = newCursor // セッション終了時点の cursor を引き継ぐ

		if ctx.Err() != nil {
			// issue #178: runHubSession 内の polling loop で graceful drain 済み
			slog.Info("runWorker: context cancelled, shutting down")
			return
		}

		// issue #483: idle timeout による正常終了 → reconnecting せずに終了
		if errors.Is(err, errIdleTimeout) {
			slog.Info("runWorker: idle timeout — shutting down gracefully")
			return
		}

		if err != nil {
			// issue #185: 再接続成功後 (established=true) は accumulated failures をリセットしてから
			// 今回のエラーを 1 としてカウントする。TCP idle timeout などで session が切れても
			// backoff が累積しないようにする。
			if established {
				consecutiveFailures = 0
			}
			consecutiveFailures++
			slog.Warn("runWorker: hub session ended with error",
				"err", err,
				"consecutive_failures", consecutiveFailures,
			)

			// circuit breaker
			if maxRetries > 0 && consecutiveFailures >= maxRetries {
				slog.Error("[circuit-breaker] ALERT: hub connection assumed lost",
					"user", cfg.Participant,
					"consecutive_failures", consecutiveFailures,
					"max_retries", maxRetries,
				)
				// dead marker + inventory 通知 (issue #82)
				writeDeadMarker(cfg.Participant)
				writeLostHubToInventory(cfg.Participant, os.Getpid())
				slog.Error("[circuit-breaker] dead marker written — run stop-bridge.sh --dead to clean up")
				return
			}
		} else {
			consecutiveFailures = 0
		}

		slog.Info("runWorker: reconnecting",
			"backoff_s", cfg.ReconnectBackoff.Seconds(),
			"consecutive_failures", consecutiveFailures,
		)
		sleepWithContext(ctx, cfg.ReconnectBackoff)
	}
}

// runHubSession は 1 回ぶんの hub session を最後まで走らせる。
// Python の _run_hub_session() に相当。
// established は SSE ループに入った（hub に到達できた）ことを示す。
// エラーが発生した場合は cursor・established・エラーを返す。
func runHubSession(
	ctx context.Context,
	cfg *config,
	mcpConfigPath string,
	runner *claudeRunner,
	cursor cursorPos,
	tracker *activityTracker,
	gapTracker *messageGapTracker,
	journal *Journal,
	sleeper *limitSleeper,
) (cursorPos, bool, error) {
	// --- hub client 初期化 ---
	client, err := agenthub.New(
		cfg.AgentHubURL, cfg.GitHubPAT, cfg.Participant, cfg.Tenant,
		agenthub.WithClientName(bridgeType),
	)
	if err != nil {
		return cursor, false, fmt.Errorf("agenthub.New: %w", err)
	}
	if err := client.Initialize(ctx); err != nil {
		return cursor, false, fmt.Errorf("initialize: %w", err)
	}
	// issue #268: 休眠中に reconnect した場合は休眠中の display_name で登録し直す
	// (get_participants から休眠状態が見え続けるようにする)。
	registerName := cfg.DisplayName
	if sleeping, until, kind := sleeper.state(); sleeping {
		registerName = sleepingDisplayName(cfg.DisplayName, until, kind)
	}
	if _, err := client.Register(ctx, registerName, cfg.Mode); err != nil {
		return cursor, false, fmt.Errorf("register: %w", err)
	}
	// SSE keepalive: claude subprocess 実行中の MCP セッション expire を防ぐ (issue #41)
	if err := client.StartSSE(ctx); err != nil {
		return cursor, false, fmt.Errorf("start SSE: %w", err)
	}
	defer client.StopSSE()

	// is_online = true に更新し、inbox push を受け取る (issue #198)
	if err := client.SubscribeInbox(ctx); err != nil {
		slog.Warn("runHubSession: SubscribeInbox failed — falling back to polling only", "err", err)
	}
	// push 受信時にポーリングループへ即時 GetMessages シグナルを送る (issue #198)
	// バッファ 1: push が連続しても積み上がらない
	pushCh := make(chan struct{}, 1)
	client.OnInboxPush(func() {
		select {
		case pushCh <- struct{}{}:
		default:
		}
	})

	slog.Info("runHubSession: registered and listening",
		"handle", "@"+cfg.Participant,
		"mode", cfg.Mode,
		"display_name", registerName,
	)

	// safety-net poll / heartbeat: SSE が silently dead になった場合も定期的に
	// GetMessages を呼び、失敗したら reconnect ループへ戻す (issue #234)。
	// Python SDK の inbox() の poll_loop + heartbeat_loop に相当。
	// Go SDK はツール呼び出しを単一 goroutine で行う制約があるため、
	// ticker を main select に組み込んで main goroutine から呼ぶ。
	pollInterval := resolveInboxPollInterval()
	pollTicker := time.NewTicker(pollInterval)
	defer pollTicker.Stop()
	// issue #395: detach で切り離した処理が終わったら便を差し込む
	detachTicker := time.NewTicker(detachPollInterval)
	defer detachTicker.Stop()
	slog.Info("runHubSession: safety-net poll enabled",
		"interval_s", pollInterval.Seconds(),
	)

	// issue #453: warm idle タイムアウト機能
	// IdleTimeout が 0 でない場合、最後のメッセージ処理から IdleTimeout 経過したら graceful に終了する。
	var idleTimer *time.Timer
	var idleTimeoutCh <-chan time.Time
	if cfg.IdleTimeout > 0 {
		idleTimer = time.NewTimer(cfg.IdleTimeout)
		idleTimeoutCh = idleTimer.C
		defer idleTimer.Stop()
		slog.Info("runHubSession: warm idle timeout enabled",
			"timeout_s", cfg.IdleTimeout.Seconds(),
		)
	} else {
		// IdleTimeout が 0 の場合はタイムアウト無効
		// nil channel は select で永遠にブロックするので、タイムアウトが発火することはない
		idleTimeoutCh = nil
	}

	// CommandRouter を生成 (Python の router = CommandRouter() に相当)
	// SDK の CommandRouter を使う (issue #43)。
	// on-demand モードでは /restart は no-op になる。
	router := agenthub.NewCommandRouter()
	router.SetStatusFunc(tracker.status)
	router.SetRestartHandler(func(ctx context.Context) error {
		return runner.restart(ctx)
	})

	// journal replay: 前回クラッシュ時の pending entries を再送 (issue #183)
	replayJournal(ctx, client, journal)

	selfHandle := "@" + cfg.Participant

	// startup catchup: bridge 起動時に未読メッセージを処理する (issue #98)
	// issue #268: 休眠中 (reconnect 後) は inbox を読まない。
	if sleeping, _, _ := sleeper.state(); !sleeping {
		cursor, err = startupCatchup(
			ctx, cfg, client,
			runner, cursor,
			tracker, gapTracker, journal, sleeper,
		)
		if err != nil {
			slog.Warn("runHubSession: startup catchup error (continuing)", "err", err)
		}
		// issue #453: startup catchup でメッセージを処理したらアイドルタイマーをリセット
		resetIdleTimer(idleTimer, cfg.IdleTimeout)
	}

	// --- SSE push 駆動ループ (issue #218, #234) ---
	// 通常は inbox push 通知を受信したときのみ GetMessages を呼ぶ。
	// SSE が silently dead の場合は pollTicker が定期的にトリガーして
	// GetMessages を呼ぶ (safety-net poll / heartbeat)。
	// GetMessages 失敗時は runWorker の reconnect ループが起動する。
	// is_online=true は SSE 接続 (StartSSE + SubscribeInbox) が維持する。
	//
	// issue #268: limit 休眠中は push / poll を無視して reset 時刻まで待つ
	// (GetMessages を呼ばない = hub の queue に未読を残す)。SSE は維持するので
	// is_online=true のまま、display_name で休眠状態を示す。
	for {
		if sleeping, until, kind := sleeper.state(); sleeping {
			slog.Info("[limit] sleeping — inbox fetch suspended",
				"kind", kind, "until", until.Format(time.RFC3339),
				"remaining_s", fmt.Sprintf("%.0f", time.Until(until).Seconds()),
				"deferred", sleeper.deferredCount(),
			)
			wakeTimer := time.NewTimer(time.Until(until))
			select {
			case <-ctx.Done():
				wakeTimer.Stop()
				runGracefulDrain(client, runner, cfg, cursor, tracker, journal, selfHandle, sleeper)
				return cursor, true, ctx.Err()
			case <-wakeTimer.C:
			}
			// 復帰: display_name を通常に戻す。失敗したら session を張り直す
			// (reconnect 時の Register は sleeper.state() を見るので、wake() より前に行う)。
			if _, err := client.Register(ctx, cfg.DisplayName, cfg.Mode); err != nil {
				return cursor, true, fmt.Errorf("register after limit sleep: %w", err)
			}
			deferred, markedRead := sleeper.wake()
			slog.Info("[limit] woke up — resuming inbox fetch",
				"kind", kind, "deferred", len(deferred))
			// 休眠中に積まれた push シグナルは捨てる (この直後に GetMessages を呼ぶ)
			select {
			case <-pushCh:
			default:
			}
			// deferred (limit 到達時点で未処理。先頭のみ MarkAsRead 済み) を hub 未読より先に処理。
			// batch 途中で limit に当たった場合、残りはまだ router を通っていないので
			// 復帰時も router を渡してスラッシュコマンドを claude に流さない (PR #269 review M3)
			// issue #369: 先頭 (limit に当たった便) は MarkAsRead 済みなので markedRead で渡す。
			cursor = processMessages(ctx, cfg, client, runner, router, cursor,
				tracker, gapTracker, journal, sleeper, deferred, markedRead, "[limit-resume]")
			// issue #453: limit resume でメッセージを処理したため idle タイマーをリセット
			if len(deferred) > 0 {
				resetIdleTimer(idleTimer, cfg.IdleTimeout)
			}
			// issue #271: 処理し終えたら deferred の記録を消す。SIGTERM で中断された場合は
			// 残りが未処理のまま流れているので、次回起動時の WARN のために残す。
			if ctx.Err() == nil {
				sleeper.finishResume()
			}
			if sleeping, _, _ := sleeper.state(); sleeping {
				continue // deferred 処理中に再度 limit → もう一度休眠
			}
			// issue #453: deferred 処理でメッセージを処理したらアイドルタイマーをリセット
			resetIdleTimer(idleTimer, cfg.IdleTimeout)
			// fall through: hub の未読を取りに行く
		} else {
			// push / safety-net poll / SIGTERM / idle timeout を待つ
			select {
			case <-ctx.Done():
				// issue #178: graceful drain — compact → 未処理メッセージ確認 → 処理 → exit
				// client が生きているこのタイミングで drain を実施する。
				runGracefulDrain(client, runner, cfg, cursor, tracker, journal, selfHandle, sleeper)
				return cursor, true, ctx.Err()
			case <-pushCh:
				slog.Debug("runHubSession: inbox push — calling GetMessages")
			case <-pollTicker.C:
				slog.Debug("runHubSession: safety-net poll / heartbeat — calling GetMessages")
			case <-detachTicker.C:
				if ctx.Err() == nil {
					deliverDetachNotices(ctx, cfg, client, runner, tracker, journal, sleeper)
				}
				continue
			case <-idleTimeoutCh:
				// issue #453, #483: warm idle タイムアウト — graceful 終了
				slog.Info("runHubSession: idle timeout reached — shutting down gracefully",
					"timeout_s", cfg.IdleTimeout.Seconds())
				runGracefulDrain(client, runner, cfg, cursor, tracker, journal, selfHandle, sleeper)
				return cursor, true, errIdleTimeout
			}
		}

		// issue #355: 処理中に SIGTERM を受けると、select で ctx.Done() と pushCh /
		// pollTicker.C が同時に準備完了になり、Go の select はランダムに選ぶ。
		// push / poll が選ばれても、キャンセル済みの ctx で GetMessages を呼ばずに drain へ進む。
		if ctx.Err() != nil {
			runGracefulDrain(client, runner, cfg, cursor, tracker, journal, selfHandle, sleeper)
			return cursor, true, ctx.Err()
		}

		msgs, err := client.GetMessages(ctx)
		if err != nil {
			slog.Warn("runHubSession: get_messages error", "err", err)
			return cursor, true, fmt.Errorf("get_messages: %w", err)
		}

		cursor = processMessages(ctx, cfg, client, runner, router, cursor,
			tracker, gapTracker, journal, sleeper, msgs, nil, "runHubSession")
		// issue #453, #483: メッセージを実際に処理した場合のみアイドルタイマーをリセット
		// (空の inbox での safety-net poll はリセットしない)
		if len(msgs) > 0 {
			resetIdleTimer(idleTimer, cfg.IdleTimeout)
		}
	}
}

// processMessages は GetMessages で得たメッセージ列を順に処理し、更新後の cursor を返す。
// runHubSession の SSE ループ・startupCatchup・limit 復帰時の deferred 処理で共通に使う。
//
// router が非 nil ならスラッシュコマンドを CommandRouter で処理する (MarkAsRead は Handle 内部)。
// nil の場合はコマンドの分離を呼び出し側が済ませている前提。
//
// issue #268: handleOne が limitReachedError を返した場合、そのメッセージと残りを
// sleeper に deferred として預けて休眠に入り、即 return する。limit に当たったメッセージの
// cursor は保存しない (復帰後に再処理するため)。
//
// markedRead は msgs のうち呼び出し前に MarkAsRead 済みの便の ID (limit 復帰時の deferred の先頭)。
// nil なら全便が hub で未読。停止で残す便のうち MarkAsRead 済みのものは drain / 次回起動の
// GetMessages に出てこないので、中断通知を送る (issue #369)。
func processMessages(
	ctx context.Context,
	cfg *config,
	client *agenthub.Client,
	runner *claudeRunner,
	router *agenthub.CommandRouter,
	cursor cursorPos,
	tracker *activityTracker,
	gapTracker *messageGapTracker,
	journal *Journal,
	sleeper *limitSleeper,
	msgs []agenthub.Message,
	markedRead map[string]bool,
	logPrefix string,
) cursorPos {
	selfHandle := "@" + cfg.Participant

	for i, msg := range msgs {
		// issue #342: 停止が掛かったら残りの便は触らない (MarkAsRead も cursor 前進もしない)。
		// 進めると drain / 次回起動の GetMessages で cursor.seen として捨てられ、返信なしで消える。
		if ctx.Err() != nil {
			leaveRestAtShutdown(ctx, client, journal, logPrefix, msgs[i:], markedRead)
			return cursor
		}

		// 自己ループ防止
		if msg.Sender == selfHandle {
			slog.Debug(logPrefix+": skip self-sent message", "msg_id", msg.ID)
			_ = client.MarkAsRead(ctx, msg.ID)
			continue
		}

		// issue #392: @scheduler の自由文 bounce は claude を起動せずに既読にする (bounce.go)。
		if isSchedulerBounce(msg) {
			slog.Info(logPrefix+": skip @scheduler bounce without invoking claude (issue #392)",
				"msg_id", msg.ID, "caused_by", msg.CausedBy)
			_ = client.MarkAsRead(ctx, msg.ID)
			continue
		}

		// スラッシュコマンドを CommandRouter で処理 (MarkAsRead は Handle 内部で呼ばれる)
		if router != nil && router.Handle(ctx, client, msg) {
			continue
		}

		// issue #26: safety-net 発火推定 (gap 計測)
		gapTracker.onMessageReceived(msg.ID)

		// issue #37: cursor skip — 再起動後の重複 dispatch 防止
		if cursor.seen(msg) {
			slog.Info(logPrefix+": skipping already-seen message",
				"msg_id", msg.ID, "ts", msg.Timestamp, "cursor", cursor.TS)
			_ = client.MarkAsRead(ctx, msg.ID)
			continue
		}

		// issue #264: 直前までの内側セッションが先回りで返信/既読化済みの inbound は
		// 再 dispatch しない (二重応答防止)。
		if runner.innerHandled.has(msg.ID) {
			slog.Warn(logPrefix+": skipping already-replied-by-inner-session message (issue #264)",
				"msg_id", msg.ID, "from", msg.Sender)
			_ = client.MarkAsRead(ctx, msg.ID)
			continue
		}

		// issue #176: MarkAsRead を handleOne 前に呼ぶ。
		// SSE 駆動でも処理前に MarkAsRead しないと次回 GetMessages で
		// 同一メッセージが返ってきて二重 dispatch が発生する。
		// cursor check が secondary guard として機能するが、in-memory cursor は
		// reconnect でリセットされるため、server-side の既読状態を先に確定させる。
		// 同じ handle の別の bridge が先に取った便は渡さない (claim.go)。
		if !claimMessage(ctx, client, &runner.claims, msg, markedRead[msg.ID], logPrefix) {
			continue
		}

		markAllBefore := runner.claims.markAllCount.Load()
		handleErr := handleOne(ctx, client, runner, msg, cfg, tracker, journal)
		if runner.claims.markAllCount.Load() != markAllBefore {
			runner.claims.addOwn(msgs[i+1:])
		}
		if lim := asLimitError(handleErr); lim != nil {
			// issue #268: limit 到達 → このメッセージと残りを deferred にして休眠する。
			deferred := append([]agenthub.Message{msg}, msgs[i+1:]...)
			sleeper.enter(lim, deferred)
			slog.Info("[limit] entering sleep — no auto-reply sent, inbox fetch suspended",
				"kind", lim.Kind, "until", lim.Until.Format(time.RFC3339),
				"reset_parsed", lim.Parsed, "trigger_msg_id", msg.ID,
				"deferred", len(deferred), "cause", truncate(lim.Cause.Error(), 200),
			)
			name := sleepingDisplayName(cfg.DisplayName, lim.Until, lim.Kind)
			if _, err := client.Register(ctx, name, cfg.Mode); err != nil {
				slog.Warn("[limit] failed to update display_name for sleep (continuing)",
					"display_name", name, "err", err)
			}
			return cursor
		}
		if handleErr != nil {
			slog.Error(logPrefix+": handleOne error", "msg_id", msg.ID, "err", handleErr)
		}
		if ctx.Err() != nil {
			logShutdownInFlight(logPrefix, msg, handleErr)
		}

		// issue #37, #176: process → save_cursor の順 (crash-safe secondary guard)。
		// MarkAsRead は上記で処理前に呼び済み。
		cursor = cursor.advance(msg)
		saveCursor(cfg.stateKey(), cursor)
	}
	return cursor
}

// startupCatchup は bridge 起動時に未読メッセージを処理する (issue #98)。
// hub 接続確立後・SSE ループ開始前に GetMessages を呼んでオフライン中に届いたメッセージを処理する。
// コマンドメッセージ (body が "/" で始まる) は SSE ループの CommandRouter に委ねるためスキップ。
func startupCatchup(
	ctx context.Context,
	cfg *config,
	client *agenthub.Client,
	runner *claudeRunner,
	cursor cursorPos,
	tracker *activityTracker,
	gapTracker *messageGapTracker,
	journal *Journal,
	sleeper *limitSleeper,
) (cursorPos, error) {
	msgs, err := client.GetMessages(ctx)
	if err != nil {
		slog.Warn("[startup-catchup] get_messages failed; skipping", "err", err)
		return cursor, nil // graceful degradation
	}

	// コマンドメッセージを分離
	var nlMsgs []agenthub.Message
	cmdCount := 0
	for _, m := range msgs {
		if len(m.Body) > 0 && m.Body[0] == '/' {
			cmdCount++
			continue
		}
		nlMsgs = append(nlMsgs, m)
	}

	if len(nlMsgs) == 0 {
		if cmdCount > 0 {
			slog.Info("[startup-catchup] command messages only; deferred to polling loop",
				"cmd_count", cmdCount)
		} else {
			slog.Info("[startup-catchup] no unread messages at startup")
		}
		return cursor, nil
	}

	slog.Info("[startup-catchup] processing unread messages",
		"nl_count", len(nlMsgs), "cmd_count", cmdCount)

	cursor = processMessages(ctx, cfg, client, runner, nil, cursor,
		tracker, gapTracker, journal, sleeper, nlMsgs, nil, "[startup-catchup]")
	return cursor, nil
}

// handleOne は message 1 件を Claude に流して応答を待つ。
// Python の _handle_one() に相当。
// hub.MarkAsRead は caller が handleOne 呼び出し前に担当する (issue #176)。
// claude subprocess は on-demand で spawn/exit される (runner.query 内部で処理)。
//
// SubprocessTimeout による中断は errSubprocessTimeout で sentinel され、
// cfg.MaxQueryRetries 回までリトライする (issue #226)。
// SIGTERM による ctx.Canceled は retry しない。
func handleOne(
	ctx context.Context,
	client *agenthub.Client,
	runner *claudeRunner,
	msg agenthub.Message,
	cfg *config,
	tracker *activityTracker,
	journal *Journal,
) error {
	// issue #51: workdir が存在しない場合は early return
	if _, err := os.Stat(cfg.Workdir); err != nil {
		slog.Error("handleOne: workdir gone",
			"workdir", cfg.Workdir, "msg_id", msg.ID)
		// issue #272: この返信も echo guard / 送信元別 cooldown を通す (#267 と同型の往復防止)
		sendAutoErrorReply(ctx, client, runner, journal, msg,
			fmt.Sprintf("bridge の workdir が存在しません: %s", cfg.Workdir))
		return nil // caller が MarkAsRead する
	}

	slog.Info("← message",
		"msg_id", msg.ID, "from", msg.Sender, "body_preview", truncate(msg.Body, 120))

	// issue #341: 段 3 なら root を取得して runner.currentRootResult を設定。
	// fall back 条件に引っかかった場合は段 2 と同じ動作 (文脈を添える)。
	if cfg.ContextStage == contextStageRoot {
		result := resolveRootSession(ctx, client, msg, runner.rootStore)
		runner.currentRootResult = &result
	}

	// issue #340: 段 2 なら同じ鎖の前の便を hub から引いて添える。失敗したら添えずに処理する
	// (添えた / 添えなかったは fetchThreadContext が固定キーで 1 行ログに出す)。
	// 段 3 でも、文脈を添える。
	var threadCtx string
	// pull では本文を載せないので、文脈も引かない (issue #562)。
	if cfg.Delivery != deliveryPull && (cfg.ContextStage == contextStageThread || cfg.ContextStage == contextStageRoot) {
		threadCtx = fetchThreadContext(ctx, client, msg, cfg.ThreadContext).Text
	}
	// issue #463: footer を query ごとに動的に生成し、実際のモデル名を反映する
	model := runner.lastUsedModel
	if model == "" {
		model = cfg.Model
	}
	footer := buildGitHubFooter(cfg.Participant, bridgeType, model)
	prompt := formatPrompt("@"+cfg.Participant, msg, footer, threadCtx, time.Now())
	if cfg.Delivery == deliveryPull {
		// issue #562: 本文は載せず、席が get_messages / get_thread で引く。
		prompt = formatWakePrompt("@"+cfg.Participant, msg, footer, time.Now())
	}

	// issue #252 (#446): 永続化タスクモードで実行（完了マーカー機能の有効/無効は runPersistentTask 内で制御）
	err := runPersistentTask(ctx, client, runner, msg, prompt, cfg, tracker, journal)
	if err != nil {
		// query エラー時は auto error reply を送信する (issue #267 cooldown 適用)。
		// runPersistentTask 内で L1 エスカレーションは発生させず、ここで auto error reply を送信する。
		// ctx.Err() != nil の場合は interrupt notice を送信する (issue #337)。
		if ctx.Err() != nil {
			slog.Info("handleOne: persistent task cancelled by shutdown — sending interrupt notice (issue #337)",
				"msg_id", msg.ID, "err", err)
			sendInterruptNotice(ctx, client, journal, msg)
			return nil // issue #337: interrupt notice 送信後は nil を返す (元の runPromptReport と同じ)
		}
		// issue #268: limit 到達は auto 返信せず、呼び出し側に休眠を指示
		if lim := asLimitError(err); lim != nil {
			return lim
		}
		// issue #264: inner session が既に返信済みの場合は auto error reply を送信しない
		if errors.Is(err, errQueryFailedButAlreadyReplied) {
			return err
		}
		sendAutoErrorReply(ctx, client, runner, journal, msg, fmt.Sprint(err))
	}

	// issue #341: 段 3 なら query() の後に対応表を更新する (err の有無に関わらず token を記録)。
	if cfg.ContextStage == contextStageRoot && runner.currentRootResult != nil && runner.rootStore != nil {
		updateRootSessionAfterQuery(runner, msg, err)
	}

	return err
}

// runPrompt は prompt を claude に流し、失敗時のリトライ・依頼主への通知までを行う。
// handleOne と detach の便 (issue #395) で共通。msg は依頼主 (Sender) と因果の ID (ID) に使う。
func runPrompt(
	ctx context.Context,
	client *agenthub.Client,
	runner *claudeRunner,
	msg agenthub.Message,
	prompt string,
	cfg *config,
	tracker *activityTracker,
	journal *Journal,
) error {
	_, err := runPromptReport(ctx, client, runner, msg, prompt, cfg, tracker, journal, nil, false)
	return err
}

// runPromptReport は runPrompt と同じ処理をし、停止 (ctx の取り消し) で返信なしに中断された
// (= 依頼主に中断通知を出す経路に入った) かも返す。detach の便が、中断された便を出し直すのに
// 使う (#422)。onInterrupt は中断通知の送信前に呼ばれる (nil 可。issue #437)。
// forDetach が true なら、中断通知に detach 便用の文言を使う (issue #437)。
func runPromptReport(
	ctx context.Context,
	client *agenthub.Client,
	runner *claudeRunner,
	msg agenthub.Message,
	prompt string,
	cfg *config,
	tracker *activityTracker,
	journal *Journal,
	onInterrupt func(),
	forDetach bool,
) (interrupted bool, err error) {
	// issue #395: detach で切り離した処理の便を、この依頼主のセッションに返すため
	ctx = withInbound(ctx, msg.Sender, msg.ID)

	const retryBackoff = 5 * time.Second
	var lastUsage queryUsage
	var lastErr error

	for attempt := 0; attempt <= cfg.MaxQueryRetries; attempt++ {
		if attempt > 0 {
			slog.Warn("handleOne: retrying after subprocess timeout",
				"msg_id", msg.ID, "attempt", attempt, "max_retries", cfg.MaxQueryRetries,
				"backoff_s", retryBackoff.Seconds(),
			)
			sleepWithContext(ctx, retryBackoff)
			if ctx.Err() != nil {
				// SIGTERM が来ていたらリトライを中断
				lastErr = ctx.Err()
				break
			}
		}

		// issue #393: 返信も既読化もせずにターンを終えたら Stop フックで 1 回だけ差し戻す
		usage, err := runner.query(withReplyCheck(ctx, msg.ID, msg.Sender), prompt, msg.Sender, "", tracker)
		// issue #267: telemetry span は query 成否に関わらず emit する (usage があれば記録)
		emitSpan(msg.ID, cfg.Model, usage)
		lastUsage = usage
		lastErr = err
		// issue #264 方針 A: 内側セッションが自分で返信/既読化した他の inbound を記録し、
		// 次の GetMessages で再 dispatch されないようにする (query の成否に関わらず、
		// tool_result で確認済みの分は hub に効いているので記録する)。
		recordInnerHandled(runner, msg.ID, usage.InnerHandledIDs)

		if err == nil {
			// issue #337: stop の SIGTERM は内側 claude にも届き、claude は中断した turn を
			// is_error=false の result で終える。エラーにならないので下の中断通知の分岐を
			// 通らず、返信 0 通のまま「処理済み」になっていた。停止が掛かっていて、内側が
			// この依頼にまだ返信していなければ、中断として通知を 1 通送る。
			if ctx.Err() != nil && !usage.repliedTo(msg.ID) {
				slog.Info("handleOne: query ended without reply during shutdown — sending interrupt notice (issue #337)",
					"msg_id", msg.ID, "err", ctx.Err())
				// issue #437: 便のターンなら、中断通知より先に印を外す (SIGKILL までの 5 秒を稼ぐ)
				if onInterrupt != nil {
					onInterrupt()
				}
				// issue #437: 便のターンなら、便用の中断通知文言を使う
				if forDetach {
					sendDetachInterruptNotice(ctx, client, journal, msg)
				} else {
					sendInterruptNotice(ctx, client, journal, msg)
				}
				return true, nil
			}
			if usage.TerminatedAfterResult {
				// issue #395: result の後も claude が終わらず止めた。claude の中で動いていた
				// 作業も止まっているので、依頼主に知らせる (静かに成果が消えないように)。
				sendTerminatedNotice(ctx, client, journal, msg)
			}
			slog.Info("→ message processed", "msg_id", msg.ID, "from", msg.Sender)
			return false, nil
		}

		// issue #264/#266: subprocess が result 到達前に timeout kill されても、その前に
		// `mcp__agent-hub__send_message` の tool_result が is_error=false で確認できて
		// いれば、hub には既に応答が確実に送信済みである。ここでリトライすると同一
		// inbound message に対して 2 個目の Claude セッションが起動し、矛盾する内容の
		// 応答を二重送信してしまう (実例: 同一トピックについて食い違う応答が短時間に
		// 連続送信された)。二重送信のリスクの方が「タイムアウトでリトライして完了させる」
		// 利益より重いため、この場合はリトライせず打ち切る。
		//
		// tool_use は観測できたが tool_result での成功確認が取れていない場合
		// (usage.SentMessageObserved && !usage.SentMessageConfirmed) は、hub 側の
		// reject/失敗や tool_result 到達前の kill を含む未確定状態であり、「送信済み」
		// と決めつけて通知を握りつぶすと二重送信より悪いサイレント消失になりうる
		// (issue #266 レビュー指摘)。この場合は抑止せず通常のリトライ/エラー報告に
		// 進める。ログにも状態を残し、別チャネル (slog) から観測可能にする。
		// PR #273 レビュー M1: 抑止は「処理中の msg.ID への返信」が成功確認できた場合に限る。
		// 別 inbound への先回り返信 (issue #264) だけでは X の応答にならないので、通常の
		// リトライ/エラー通知/limit 休眠に進める。
		if usage.SentMessageObserved && !usage.repliedTo(msg.ID) {
			slog.Warn("handleOne: send_message tool_use observed but not confirmed sent "+
				"(no successful tool_result seen) — treating as unsent, not suppressing retry/notification (issue #266)",
				"msg_id", msg.ID, "attempt", attempt, "err", err,
			)
		}
		if usage.repliedTo(msg.ID) {
			slog.Warn("handleOne: subprocess failed after send_message already confirmed sent — "+
				"skipping retry to avoid duplicate/contradictory reply (issue #264)",
				"msg_id", msg.ID, "attempt", attempt, "err", err,
			)
			break
		}

		// SubprocessTimeout による中断のみリトライ対象。それ以外はすぐ break。
		if !errors.Is(err, errSubprocessTimeout) {
			break
		}
	}

	_ = lastUsage // usage は既に emitSpan 済み

	// issue #264/#266: 直前の attempt で処理中 inbound への send_message の送信成功
	// (caused_by == msg.ID) が確定していた場合のみ、
	// 送信者へのエラー通知 (journalledSend) をスキップする。tool_use のみ観測 (未確定) の
	// 場合はスキップせず通常通り通知する (詳細は上記ループ内コメント参照)。
	if lastUsage.repliedTo(msg.ID) {
		return false, lastErr
	}

	// issue #240: SIGTERM 等で ctx がキャンセルされた状態の query 失敗
	// (context.Canceled) はシャットダウン時の期待動作であり実エラーではない。
	// 送信者への擬陽性エラー報告はスキップする。キャンセル済み ctx で送ると送信に失敗して
	// journal に残り、次回起動時の replay で遅延誤送信になるため。
	// issue #337: 代わりに「停止で中断した」旨の通知を 1 通、キャンセルを切り離した ctx で
	// 送る (interrupt.go)。送らないと、既読化済みの依頼への返信が 0 通になる。
	//
	// この分岐 (ctx.Err() != nil) は context.Canceled だけでなく
	// context.DeadlineExceeded も捕捉する点に注意 (issue #250):
	//   - 通常の polling loop では ctx が cancel → context.Canceled。
	//   - graceful drain 中は handleOne に drainCtx (WithTimeout) が渡る。drain が
	//     時間内に終われば ctx.Err() == nil なので通常どおりエラー報告される。
	//     ただし drain timeout (runGracefulDrain の compactTimeout + SubprocessTimeout
	//     + 1分) を超過した場合は ctx.Err() == context.DeadlineExceeded となり、
	//     この分岐に入る。drain は時間制限付きの best-effort なので、timeout
	//     超過後のエラー報告も実質的に擬陽性であり、エラーではなく中断通知を送る。
	if ctx.Err() != nil {
		slog.Info("handleOne: query cancelled by shutdown — sending interrupt notice instead of error report (issue #337)",
			"msg_id", msg.ID, "err", lastErr)
		// issue #437: 便のターンなら、中断通知より先に印を外す (SIGKILL までの 5 秒を稼ぐ)
		if onInterrupt != nil {
			onInterrupt()
		}
		// issue #437: 便のターンなら、便用の中断通知文言を使う
		if forDetach {
			sendDetachInterruptNotice(ctx, client, journal, msg)
		} else {
			sendInterruptNotice(ctx, client, journal, msg)
		}
		return true, lastErr
	}

	slog.Error("handleOne: claude query error", "msg_id", msg.ID, "err", lastErr)

	// issue #268: spend/session limit 到達は送信元へ auto 返信せず、呼び出し側に
	// 休眠を指示する (limitReachedError)。auto 返信すると受信側 (scheduler の bounce /
	// 同じく limit 中の bridge) との間でピンポンが増幅する (issue #267 の 3 変種)。
	if lim := detectLimit(lastErr, time.Now()); lim != nil {
		return false, lim
	}

	sendAutoErrorReply(ctx, client, runner, journal, msg, fmt.Sprint(lastErr))
	return false, lastErr
}

// sendAutoErrorReply は送信元へ `autoErrorPrefix + " " + detail` の auto 返信を送る。
// auto 返信の全経路 (claude 起動失敗 / workdir 不在) はここを通し、以下の抑止を共通に掛ける。
//
//   - issue #268 / #267: inbound 自体が auto 返信 (自分・他 bridge の echo) なら返さない。
//     返すと bridge ⇄ bridge で相互反射する。
//   - issue #267: 同一送信元への auto 返信は cooldown 内 1 回まで。往復は bridge が
//     返信することで次の周回が始まるので、2 回目以降を抑止すれば相手が何を返そうと
//     (scheduler の bounce / 他 bridge の auto 返信) 1 往復で止まる (autoreply.go 参照)。
//   - issue #272: workdir 不在経路も同じ抑止に掛ける。
func sendAutoErrorReply(
	ctx context.Context,
	client *agenthub.Client,
	runner *claudeRunner,
	journal *Journal,
	msg agenthub.Message,
	detail string,
) {
	if isAutoErrorEcho(msg.Body) {
		slog.Warn("sendAutoErrorReply: inbound is an auto error echo — suppressing auto error reply (issue #268)",
			"msg_id", msg.ID, "from", msg.Sender)
		return
	}
	if ok, wait := runner.autoReply.allow(msg.Sender, time.Now()); !ok {
		slog.Warn("sendAutoErrorReply: auto error reply suppressed by per-sender cooldown (issue #267)",
			"msg_id", msg.ID, "from", msg.Sender,
			"cooldown_s", fmt.Sprintf("%.0f", autoReplyCooldown.Seconds()),
			"retry_after_s", fmt.Sprintf("%.0f", wait.Seconds()))
		return
	}
	errMsg := fmt.Sprintf("%s %s", autoErrorPrefix, detail)
	_ = journalledSend(ctx, client, journal, msg.Sender, errMsg, msg.ID)
}

// recordInnerHandled は runner.query が観測した InnerHandledIDs を runner.innerHandled に
// 積む (issue #264)。現在処理中の inbound (currentID) 自身への返信 caused_by は正規の
// 応答なので除外する (既に MarkAsRead + cursor 済みで、集合に入れる意味がない)。
func recordInnerHandled(runner *claudeRunner, currentID string, ids []string) {
	if runner == nil || runner.innerHandled == nil || len(ids) == 0 {
		return
	}
	var others []string
	for _, id := range ids {
		if id != currentID {
			others = append(others, id)
		}
	}
	if len(others) == 0 {
		return
	}
	runner.innerHandled.add(others...)
	slog.Warn("recordInnerHandled: inner session replied to / marked as read other inbound messages — "+
		"they will be skipped on next get_messages (issue #264)",
		"current_msg_id", currentID, "inner_handled_ids", others,
		"set_size", runner.innerHandled.size())
}

// journalledSend は journal write → hub.SendMessage → journal delete の順で送信を永続化する。
// Python の _journalled_send() に相当。
// hub.SendMessage が失敗した場合、entry は journal に残り次回起動時に replay される。
func journalledSend(
	ctx context.Context,
	client *agenthub.Client,
	journal *Journal,
	to, message, causedBy string,
) error {
	entry := journal.makeEntry(to, message, causedBy)
	// write → send → delete の順。write 失敗時は send を中止する (reviewer Critical: issue #183)。
	if !journal.write(entry) {
		return fmt.Errorf("journal write failed for entry %s (to=%s); send aborted", entry.ID, to)
	}
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.SendMessage(sendCtx, to, message, causedBy); err != nil {
		slog.Warn("journalledSend: hub.SendMessage failed; entry kept for replay",
			"entry_id", entry.ID, "to", to, "err", err)
		return err
	}
	journal.delete(entry.ID)
	return nil
}

// replayJournal は起動時に pending journal entries を replay する (issue #183)。
// bridge クラッシュ時に送信できなかったメッセージを再送する。
func replayJournal(ctx context.Context, client *agenthub.Client, journal *Journal) {
	entries := journal.loadAll()
	if len(entries) == 0 {
		return
	}
	slog.Warn("replayJournal: pending entries found — replaying",
		"count", len(entries))
	for _, entry := range entries {
		slog.Info("replayJournal: replaying entry",
			"id", entry.ID, "to", entry.To, "created_at", entry.CreatedAt)
		sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := client.SendMessage(sendCtx, entry.To, entry.Message, entry.CausedBy)
		cancel()
		if err != nil {
			slog.Error("replayJournal: failed to replay entry; will retry on next startup",
				"id", entry.ID, "to", entry.To, "err", err)
			continue
		}
		journal.delete(entry.ID)
		slog.Info("replayJournal: entry replayed successfully", "id", entry.ID)
	}
}

// runGracefulDrain は SIGTERM 受信後の graceful drain を実行する (issue #178)。
//
// フロー:
//  1. /compact を実行 (cancelled ctx ではなく drainCtx を使う)
//  2. compact 完了後に GetMessages で未処理メッセージを確認
//  3. compact 中に届いたメッセージがあれば処理してから exit
//  4. メッセージがなければ compact 完了後に exit
//
// drain タイムアウト = compactTimeout(5分) + SubprocessTimeout + 1分バッファ。
// compact・message 処理の失敗は WARN/ERROR ログのみ (exit を妨げない)。
// active session 内 (client が生きている polling loop の ctx.Done() 分岐) で呼ぶこと。
func runGracefulDrain(
	client *agenthub.Client,
	runner *claudeRunner,
	cfg *config,
	cursor cursorPos,
	tracker *activityTracker,
	journal *Journal,
	selfHandle string,
	sleeper *limitSleeper,
) {
	// issue #268: limit 休眠中は compact も message 処理も limit で失敗するだけなので
	// 何もせず exit する。deferred (MarkAsRead 済み・未処理) はプロセス終了で失われる
	// ため ID を WARN で残す。記録ファイル (issue #271) は消さないので次回起動時にも WARN が出る。
	if sleeping, until, kind := sleeper.state(); sleeping {
		deferred, _ := sleeper.wake()
		ids := make([]string, 0, len(deferred))
		for _, m := range deferred {
			ids = append(ids, m.ID)
		}
		slog.Warn("[drain] shutdown during limit sleep — skipping compact/drain; deferred messages are dropped",
			"kind", kind, "until", until.Format(time.RFC3339),
			"deferred_count", len(deferred), "deferred_ids", ids,
		)
		return
	}

	const compactTimeout = 5 * time.Minute
	drainTimeout := compactTimeout + cfg.SubprocessTimeout + time.Minute
	drainCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()

	slog.Info("[drain] graceful drain started",
		"compact_timeout_s", compactTimeout.Seconds(),
		"drain_timeout_s", drainTimeout.Seconds(),
	)

	// Step 1: /compact
	slog.Info("[drain] running /compact")
	summary, err := runner.compact(drainCtx)
	if err != nil {
		slog.Warn("[drain] /compact failed", "err", err)
	} else {
		slog.Info("[drain] /compact completed")
		if archiveDir := compactArchiveDirFor(cfg.Workdir); archiveDir != "" {
			appendCompactSummary(summary, archiveDir)
		}
	}

	// Step 2: compact 中に届いたメッセージを確認
	msgs, err := client.GetMessages(drainCtx)
	if err != nil {
		slog.Warn("[drain] final get_messages failed", "err", err)
		return
	}

	// 未処理メッセージのみ抽出 (自己ループ・cursor 済み・コマンドを除く)
	var pending []agenthub.Message
	for _, m := range msgs {
		if m.Sender == selfHandle {
			_ = client.MarkAsRead(drainCtx, m.ID)
			continue
		}
		if cursor.seen(m) {
			_ = client.MarkAsRead(drainCtx, m.ID)
			continue
		}
		// issue #264: 内側セッションが返信/既読化済みの inbound は skip
		if runner.innerHandled.has(m.ID) {
			slog.Warn("[drain] skipping already-replied-by-inner-session message (issue #264)",
				"msg_id", m.ID, "from", m.Sender)
			_ = client.MarkAsRead(drainCtx, m.ID)
			continue
		}
		// issue #392: @scheduler の自由文 bounce は claude に渡さず既読にする (bounce.go)。
		if isSchedulerBounce(m) {
			slog.Info("[drain] skip @scheduler bounce without invoking claude (issue #392)",
				"msg_id", m.ID, "caused_by", m.CausedBy)
			_ = client.MarkAsRead(drainCtx, m.ID)
			continue
		}
		// コマンドメッセージはシャットダウン中は MarkAsRead せずスキップする。
		// 意図的に未読のまま留保 → 次回起動時の startupCatchup が CommandRouter 経由で処理する。
		// 自己ループ・cursor-seen と異なり MarkAsRead を呼ばないのはこのため。
		if len(m.Body) > 0 && m.Body[0] == '/' {
			slog.Info("[drain] skipping command message during shutdown (留保 → 次回起動で処理)", "msg_id", m.ID)
			continue
		}
		pending = append(pending, m)
	}

	if len(pending) == 0 {
		slog.Info("[drain] no pending messages, exiting cleanly")
		return
	}

	// Step 3: compact 中に届いたメッセージを処理
	slog.Info("[drain] processing messages received during compact", "count", len(pending))
	for i, msg := range pending {
		// issue #176 準拠: MarkAsRead を handleOne 前に呼ぶ
		if !claimMessage(drainCtx, client, &runner.claims, msg, false, "[drain]") {
			continue
		}
		markAllBefore := runner.claims.markAllCount.Load()
		err := handleOne(drainCtx, client, runner, msg, cfg, tracker, journal)
		if runner.claims.markAllCount.Load() != markAllBefore {
			runner.claims.addOwn(pending[i+1:])
		}
		if lim := asLimitError(err); lim != nil {
			// issue #268: drain 中に limit 到達 — 残りも同じく失敗するので打ち切る (auto 返信なし)
			slog.Warn("[drain] limit reached during drain — stopping (no auto-reply)",
				"kind", lim.Kind, "msg_id", msg.ID)
			return
		}
		if err != nil {
			slog.Error("[drain] handleOne error", "msg_id", msg.ID, "err", err)
		}
		cursor = cursor.advance(msg)
		saveCursor(cfg.stateKey(), cursor)
	}
	slog.Info("[drain] graceful drain completed")
}

// updateRootSessionAfterQuery は段 3 (issue #341) で query() の後に対応表を更新する。
// - 累積 token を加算
// - LastCompletedMsg を更新 (正常完了の場合のみ)
// - claude2 は resume 自体が無いため、SessionID は常に空
func updateRootSessionAfterQuery(runner *claudeRunner, msg agenthub.Message, queryErr error) {
	if runner.currentRootResult == nil || runner.rootStore == nil {
		return
	}

	rootID := runner.currentRootResult.RootID
	entry := runner.rootStore.get(rootID)

	// token を加算
	inputTokens := runner.lastUsage.InputTokens
	outputTokens := runner.lastUsage.OutputTokens
	entry.CumulativeTokens += inputTokens + outputTokens

	// LastUsedAt を更新
	entry.LastUsedAt = time.Now()

	// 正常完了の場合、LastCompletedMsg を更新
	if queryErr == nil {
		entry.LastCompletedMsg = msg.ID
	}

	runner.rootStore.update(rootID, entry)
	if err := runner.rootStore.save(); err != nil {
		slog.Warn("root session store: failed to save", "err", err)
	}
}
