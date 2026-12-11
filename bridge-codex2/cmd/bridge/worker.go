// worker.go — Bridge worker main loop
//
// bridge-claude2 の worker.go に相当するが、compact ステップを省略している。
// codex CLI には /compact 相当の機能がないため、runGracefulDrain では
// compact をスキップして未処理メッセージの drain のみ実施する。
//
// runWorker: bridge のメインエントリポイント。cursor / journal / tracker / gap_tracker を
//
//	初期化して runHubSession を reconnect ループで回す。
//	codexRunner は状態を持つ (hasSession) ため、reconnect をまたいで単一インスタンスを共有する。
//
// runHubSession: 1 回ぶんの hub session を最後まで走らせる。
//
//	journal replay → startup catchup → polling loop (CommandRouter + handleOne)
//	SSE SubscribeInbox で is_online=true に更新し、push 受信時は即時 GetMessages を発火する (issue #198)。
//	push が来なくても PollInterval ごとにフォールバックポーリングを行う。
//	SIGTERM 受信時は polling loop 内で runGracefulDrain() を呼んでから exit する。
//
// startupCatchup: bridge 起動時に未読メッセージを処理する。
//
// handleOne: message 1 件を codex に流して応答を待つ。
//
//	codex subprocess は on-demand で spawn/exit する。
//
// journalledSend: journal write → hub.SendMessage → journal delete の順で送信を永続化する。
//
// replayJournal: 起動時に pending journal entries を replay する。
//
// runGracefulDrain: SIGTERM 時の graceful drain。
//
//	compact なし → 未処理メッセージ確認 → メッセージがあれば処理 → exit。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

// runWorker はブリッジの outer loop。
// cursor / journal / tracker / gap_tracker を outer loop をまたいで共有する。
// codexRunner は hasSession 状態を持つため reconnect をまたいで単一インスタンスを共有する。
func runWorker(ctx context.Context, cfg *config) {
	cursor := bridge.LoadCursor(cursorFileTemplate, bridge.StateKey(cfg.Tenant, cfg.User))
	journal := bridge.NewJournal(bridge.StateKey(cfg.Tenant, cfg.User))
	tracker := &activityTracker{}
	gapTracker := &messageGapTracker{}
	runner := newCodexRunner(cfg)

	maxRetries := cfg.MaxRetries
	consecutiveFailures := 0

	for {
		select {
		case <-ctx.Done():
			slog.Info("runWorker: shutting down (no active session)")
			return
		default:
		}

		newCursor, established, err := runHubSession(
			ctx, cfg,
			runner, cursor, tracker, gapTracker, journal,
		)
		cursor = newCursor

		if ctx.Err() != nil {
			slog.Info("runWorker: context cancelled, shutting down")
			return
		}

		if err != nil {
			if established {
				consecutiveFailures = 0
			}
			consecutiveFailures++
			slog.Warn("runWorker: hub session ended with error",
				"err", err,
				"consecutive_failures", consecutiveFailures,
			)

			if maxRetries > 0 && consecutiveFailures >= maxRetries {
				slog.Error("[circuit-breaker] ALERT: hub connection assumed lost",
					"user", cfg.User,
					"consecutive_failures", consecutiveFailures,
					"max_retries", maxRetries,
				)
				writeDeadMarker(cfg.User)
				writeLostHubToInventory(cfg.User, os.Getpid())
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
func runHubSession(
	ctx context.Context,
	cfg *config,
	runner *codexRunner,
	cursor bridge.CursorPos,
	tracker *activityTracker,
	gapTracker *messageGapTracker,
	journal *bridge.Journal,
) (bridge.CursorPos, bool, error) {
	client, err := agenthub.New(
		cfg.AgentHubURL, cfg.GitHubPAT, cfg.User, cfg.Tenant,
		agenthub.WithClientName("bridge-codex2"),
	)
	if err != nil {
		return cursor, false, fmt.Errorf("agenthub.New: %w", err)
	}
	if err := client.Initialize(ctx); err != nil {
		return cursor, false, fmt.Errorf("initialize: %w", err)
	}
	if _, err := client.Register(ctx, cfg.DisplayName, cfg.Mode); err != nil {
		return cursor, false, fmt.Errorf("register: %w", err)
	}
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
		"handle", "@"+cfg.User,
		"mode", cfg.Mode,
		"display_name", cfg.DisplayName,
	)

	router := agenthub.NewCommandRouter()
	router.SetStatusFunc(tracker.status)
	router.SetRestartHandler(func(ctx context.Context) error {
		return runner.restart(ctx)
	})

	replayJournal(ctx, client, journal)

	cursor, err = startupCatchup(
		ctx, cfg, client,
		runner, cursor,
		tracker, gapTracker, journal,
	)
	if err != nil {
		slog.Warn("runHubSession: startup catchup error (continuing)", "err", err)
	}

	selfHandle := "@" + cfg.User

	// issue #397: detach で切り離した処理が終わったら便を差し込む。Go SDK のツール呼び出しは
	// 単一 goroutine で行う制約があるので、hub の受信と同じこのループから呼ぶ。
	detachTicker := time.NewTicker(detachPollInterval)
	defer detachTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			runGracefulDrain(client, runner, cfg, cursor, tracker, journal, selfHandle)
			return cursor, true, ctx.Err()
		default:
		}

		msgs, err := client.GetMessages(ctx)
		if err != nil {
			slog.Warn("runHubSession: get_messages error", "err", err)
			return cursor, true, fmt.Errorf("get_messages: %w", err)
		}

		for i, msg := range msgs {
			// issue #342: 停止が掛かったら残りの便は触らない (MarkAsRead も cursor 前進もしない)。
			// 進めると drain / 次回起動の GetMessages で cursor.seen として捨てられ、返信なしで消える。
			if ctx.Err() != nil {
				logShutdownLeftUnread("runHubSession", msgs[i:])
				break
			}

			if msg.Sender == selfHandle {
				slog.Debug("runHubSession: skip self-sent message", "msg_id", msg.ID)
				// best-effort: 失敗は致命的でなく、次回 polling で再試行される
				_ = client.MarkAsRead(ctx, msg.ID)
				continue
			}

			if router.Handle(ctx, client, msg) {
				continue
			}

			gapTracker.onMessageReceived(msg.ID)

			if cursor.Seen(msg) {
				slog.Info("runHubSession: skipping already-seen message",
					"msg_id", msg.ID, "ts", msg.Timestamp, "cursor", cursor.TS)
				// best-effort: 失敗は致命的でなく、次回 polling で再試行される
				_ = client.MarkAsRead(ctx, msg.ID)
				continue
			}

			// issue #336 #4: 内側 codex が先回りで返信済みの inbound は流さない (二重返信防止)
			if runner.innerReplied.has(msg.ID) {
				slog.Warn("runHubSession: skipping already-replied-by-inner-codex message (issue #336)",
					"msg_id", msg.ID, "from", msg.Sender)
				_ = client.MarkAsRead(ctx, msg.ID)
				continue
			}

			// issue #176: MarkAsRead を handleOne 前に呼ぶ。pull では席が先に既読にした便は起こさない (#562)
			if !bridge.ClaimForWake(ctx, client, cfg.Delivery == bridge.DeliveryPull, msg, "runHubSession") {
				cursor = cursor.Advance(msg)
				bridge.SaveCursor(cursorFileTemplate, bridge.StateKey(cfg.Tenant, cfg.User), cursor)
				continue
			}

			handleErr := handleOne(ctx, client, runner, msg, cfg, tracker, journal)
			if handleErr != nil {
				slog.Error("runHubSession: handleOne error", "msg_id", msg.ID, "err", handleErr)
			}
			if ctx.Err() != nil {
				logShutdownInFlight("runHubSession", msg, handleErr)
			}

			cursor = cursor.Advance(msg)
			bridge.SaveCursor(cursorFileTemplate, bridge.StateKey(cfg.Tenant, cfg.User), cursor)
		}

		// push を受信すれば即時ループ、なければ PollInterval 待機 (issue #198)
		// issue #397: 待つ間に detach の便を出す。便を出しても hub の取得は早めない (push / poll を待ち続ける)
		pollTimer := time.NewTimer(cfg.PollInterval)
	wait:
		for {
			select {
			case <-ctx.Done():
				pollTimer.Stop()
				// 次ループ先頭の ctx.Done() check で drain が走る
				break wait
			case <-pushCh:
				pollTimer.Stop()
				slog.Debug("runHubSession: inbox push — immediate GetMessages")
				break wait
			case <-pollTimer.C:
				// timer fired; already drained — Stop() unnecessary
				break wait
			case <-detachTicker.C:
				if ctx.Err() == nil {
					deliverDetachNotices(ctx, cfg, client, runner, tracker, journal)
				}
			}
		}
	}
}

// startupCatchup は bridge 起動時に未読メッセージを処理する。
func startupCatchup(
	ctx context.Context,
	cfg *config,
	client *agenthub.Client,
	runner *codexRunner,
	cursor bridge.CursorPos,
	tracker *activityTracker,
	gapTracker *messageGapTracker,
	journal *bridge.Journal,
) (bridge.CursorPos, error) {
	msgs, err := client.GetMessages(ctx)
	if err != nil {
		slog.Warn("[startup-catchup] get_messages failed; skipping", "err", err)
		return cursor, nil
	}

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

	selfHandle := "@" + cfg.User

	for i, msg := range nlMsgs {
		// issue #342: 停止が掛かったら残りの便は触らない (MarkAsRead も cursor 前進もしない)
		if ctx.Err() != nil {
			logShutdownLeftUnread("[startup-catchup]", nlMsgs[i:])
			break
		}

		if msg.Sender == selfHandle {
			// best-effort: 失敗は致命的でなく、次回 polling で再試行される
			_ = client.MarkAsRead(ctx, msg.ID)
			continue
		}

		if cursor.Seen(msg) {
			slog.Info("[startup-catchup] skipping seen message",
				"msg_id", msg.ID, "ts", msg.Timestamp, "cursor", cursor.TS)
			// best-effort: 失敗は致命的でなく、次回 polling で再試行される
			_ = client.MarkAsRead(ctx, msg.ID)
			continue
		}

		// issue #336 #4: 内側 codex が先回りで返信済みの inbound は流さない
		if runner.innerReplied.has(msg.ID) {
			slog.Warn("[startup-catchup] skipping already-replied-by-inner-codex message (issue #336)",
				"msg_id", msg.ID, "from", msg.Sender)
			_ = client.MarkAsRead(ctx, msg.ID)
			continue
		}

		gapTracker.onMessageReceived(msg.ID)

		if !bridge.ClaimForWake(ctx, client, cfg.Delivery == bridge.DeliveryPull, msg, "[startup-catchup]") {
			cursor = cursor.Advance(msg)
			bridge.SaveCursor(cursorFileTemplate, bridge.StateKey(cfg.Tenant, cfg.User), cursor)
			continue
		}

		handleErr := handleOne(ctx, client, runner, msg, cfg, tracker, journal)
		if handleErr != nil {
			slog.Error("[startup-catchup] handleOne error", "msg_id", msg.ID, "err", handleErr)
		}
		if ctx.Err() != nil {
			logShutdownInFlight("[startup-catchup]", msg, handleErr)
		}

		cursor = cursor.Advance(msg)
		bridge.SaveCursor(cursorFileTemplate, bridge.StateKey(cfg.Tenant, cfg.User), cursor)
	}

	return cursor, nil
}

// handleOne は message 1 件を codex に流して応答を待つ。
//
// 失敗時の扱い (issue #336、約束 C1・C4):
//   - SubprocessTimeout 到達 (errSubprocessTimeout): リトライせず、送信元へエラーを 1 回返す。
//     リトライすると実際に作業できる時間が上限の数倍になり、「何分まで作業できるか」が決まらなくなる
//   - 内側 codex が処理中の inbound へ返信済み (caused_by=msg.ID が成功): エラーは返さない
//     (返すと 1 依頼に 2 返信になる)
//   - SIGTERM 等で ctx がキャンセル済み: エラーは返さず、「停止で中断した」旨の通知を 1 通返す
//     (issue #337、interrupt.go)。エラーを返さないのは、キャンセルは失敗ではないため
//     (bridge-claude2 #240 / #250)。通知はキャンセルを切り離した ctx で送る
func handleOne(
	ctx context.Context,
	client *agenthub.Client,
	runner *codexRunner,
	msg agenthub.Message,
	cfg *config,
	tracker *activityTracker,
	journal *bridge.Journal,
) error {
	if _, err := os.Stat(cfg.Workdir); err != nil {
		slog.Error("handleOne: workdir gone",
			"workdir", cfg.Workdir, "msg_id", msg.ID)
		sendAutoErrorReply(ctx, client, runner, journal, msg,
			fmt.Sprintf("bridge の workdir が存在しません: %s", cfg.Workdir))
		return nil
	}

	slog.Info("← message",
		"msg_id", msg.ID, "from", msg.Sender, "body_preview", bridge.Truncate(msg.Body, 120))

	// issue #341: 段 3 なら root を取得して runner.currentRootResult を設定。
	// fall back 条件に引っかかった場合は段 2 と同じ動作 (文脈を添えるが resume しない)。
	if cfg.ContextStage == bridge.ContextStageRoot {
		result := resolveRootSession(ctx, client, msg, runner.rootStore)
		runner.currentRootResult = &result
		// fall back 時は runner.currentRootResult を nil にして、buildArgs() が新規セッションを選ぶようにする
		if result.Outcome == rootOutcomeFallbackStage2 {
			runner.currentRootResult = nil
		}
	}

	// issue #340: 段 2 なら同じ鎖の前の便を hub から引いて添える。失敗したら添えずに処理する
	// (添えた / 添えなかったは bridge.FetchThreadContext が固定キーで 1 行ログに出す)。
	// 段 3 でも、文脈を添える。
	// issue #562: pull では本文も文脈も載せない (席が get_thread / get_messages で引く)。
	var prompt string
	if cfg.Delivery == bridge.DeliveryPull {
		prompt = formatWakePrompt("@"+cfg.User, msg, cfg.GitHubFooter, time.Now())
	} else {
		var threadCtx string
		if cfg.ContextStage == bridge.ContextStageThread || cfg.ContextStage == bridge.ContextStageRoot {
			threadCtx = bridge.FetchThreadContext(ctx, client, msg, cfg.ThreadContext).Text
		}
		prompt = formatPrompt("@"+cfg.User, msg, cfg.GitHubFooter, threadCtx, time.Now())
	}
	_, err := runPromptReport(ctx, client, runner, msg, prompt, cfg, tracker, journal, nil, false)

	// issue #341: 段 3 なら query() の後に対応表を更新する。
	// runPromptReport() の中で query() が呼ばれて runner.lastUsage が設定されるので、それを使う。
	if cfg.ContextStage == bridge.ContextStageRoot && runner.currentRootResult != nil && runner.rootStore != nil {
		updateRootSessionAfterQuery(runner, msg)
	}

	return err
}

// runPromptReport は prompt を codex に流し、失敗時の依頼主への通知までを行う。handleOne と
// detach の便 (issue #397) で共通。msg は依頼主 (Sender) と因果の ID (ID) に使う。
// 停止 (ctx の取り消し) で返信なしに中断された (= 依頼主に中断通知を出す経路に入った) かも返す。
// detach の便が、中断された便を出し直すのに使う。
// onInterrupt は中断通知の送信前に呼ばれる (nil 可。issue #437)。
// forDetach が true なら、中断通知に detach 便用の文言を使う (issue #437)。
func runPromptReport(
	ctx context.Context,
	client *agenthub.Client,
	runner *codexRunner,
	msg agenthub.Message,
	prompt string,
	cfg *config,
	tracker *activityTracker,
	journal *bridge.Journal,
	onInterrupt func(),
	forDetach bool,
) (interrupted bool, err error) {
	// issue #397: detach で切り離した処理の便を、この依頼主に返すため
	ctx = withInbound(ctx, msg.Sender, msg.ID)
	usage, err := runner.query(ctx, prompt, msg.Sender, tracker)
	emitSpan(msg.ID, cfg.Model, usage)
	// issue #336 #4: 内側 codex が先回りで返信した他の inbound を記録する (query の成否に関わらず、
	// 成功を確認できた送信は hub に届いている)
	recordInnerReplied(runner, msg.ID, usage.RepliedCausedBy)
	if err == nil {
		if len(usage.UnfinishedCommands) > 0 {
			// issue #397: 終わっていないコマンドを残してターンが終わった。コマンドは codex の
			// 終了と一緒に止まっているので、依頼主に知らせる (静かに成果が消えないように)。
			// issue #433 Suggestion 4: ctx キャンセル後でも通知を送る (sendUnfinishedNotice は WithoutCancel で送る)
			sendUnfinishedNotice(ctx, client, journal, msg, usage.UnfinishedCommands, usage.SkippedLines)
		}
		slog.Info("→ message processed", "msg_id", msg.ID, "from", msg.Sender)
		return false, nil
	}

	if usage.repliedTo(msg.ID) {
		slog.Warn("handleOne: codex failed after replying to this message — suppressing error report "+
			"to avoid a second reply (issue #336)",
			"msg_id", msg.ID, "err", err)
		return false, err
	}
	if ctx.Err() != nil {
		slog.Info("handleOne: query cancelled by shutdown — sending interrupt notice instead of error report (issue #337)",
			"msg_id", msg.ID, "err", err)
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
		return true, err
	}

	slog.Error("handleOne: codex query error", "msg_id", msg.ID, "err", err)
	sendAutoErrorReply(ctx, client, runner, journal, msg, fmt.Sprint(err))
	return false, err
}

// sendAutoErrorReply は送信元へ `autoErrorPrefix + " " + detail` の auto 返信を送る。
// auto 返信の全経路 (codex 失敗 / workdir 不在) はここを通し、echo 抑止と送信元別 cooldown を
// 共通に掛ける (issue #336 #3、autoreply.go 参照)。
func sendAutoErrorReply(
	ctx context.Context,
	client *agenthub.Client,
	runner *codexRunner,
	journal *bridge.Journal,
	msg agenthub.Message,
	detail string,
) {
	if isAutoErrorEcho(msg.Body) {
		slog.Warn("sendAutoErrorReply: inbound is an auto reply — suppressing auto error reply (issue #336)",
			"msg_id", msg.ID, "from", msg.Sender)
		return
	}
	if ok, wait := runner.autoReply.allow(msg.Sender, time.Now()); !ok {
		slog.Warn("sendAutoErrorReply: auto error reply suppressed by per-sender cooldown (issue #336)",
			"msg_id", msg.ID, "from", msg.Sender,
			"cooldown_s", fmt.Sprintf("%.0f", autoReplyCooldown.Seconds()),
			"retry_after_s", fmt.Sprintf("%.0f", wait.Seconds()))
		return
	}
	errMsg := fmt.Sprintf("%s %s", autoErrorPrefix, detail)
	_ = journalledSend(ctx, client, journal, msg.Sender, errMsg, msg.ID)
}

// recordInnerReplied は内側 codex が返信した inbound ID を runner.innerReplied に積む。
// 処理中の inbound (currentID) への返信は正規の応答なので除外する。
func recordInnerReplied(runner *codexRunner, currentID string, ids []string) {
	if runner == nil || runner.innerReplied == nil {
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
	runner.innerReplied.add(others...)
	slog.Warn("recordInnerReplied: inner codex replied to other inbound messages — "+
		"they will be skipped on next get_messages (issue #336)",
		"current_msg_id", currentID, "inner_replied_ids", others)
}

// journalledSend は journal write → hub.SendMessage → journal delete の順で送信を永続化する。
func journalledSend(
	ctx context.Context,
	client *agenthub.Client,
	journal *bridge.Journal,
	to, message, causedBy string,
) error {
	entry := journal.MakeEntry(to, message, causedBy)
	if !journal.Write(entry) {
		return fmt.Errorf("journal write failed for entry %s (to=%s); send aborted", entry.ID, to)
	}
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.SendMessage(sendCtx, to, message, causedBy); err != nil {
		slog.Warn("journalledSend: hub.SendMessage failed; entry kept for replay",
			"entry_id", entry.ID, "to", to, "err", err)
		return err
	}
	journal.Delete(entry.ID)
	return nil
}

// replayJournal は起動時に pending journal entries を replay する。
func replayJournal(ctx context.Context, client *agenthub.Client, journal *bridge.Journal) {
	entries := journal.LoadAll()
	if len(entries) == 0 {
		return
	}
	slog.Warn("replayJournal: pending entries found — replaying", "count", len(entries))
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
		journal.Delete(entry.ID)
		slog.Info("replayJournal: entry replayed successfully", "id", entry.ID)
	}
}

// runGracefulDrain は SIGTERM 受信後の graceful drain を実行する。
//
// bridge-claude2 の runGracefulDrain と異なり compact ステップを省略する。
// codex CLI には /compact 相当の機能がないため。
//
// フロー:
//  1. GetMessages で未処理メッセージを確認
//  2. メッセージがあれば処理してから exit
//  3. メッセージがなければそのまま exit
func runGracefulDrain(
	client *agenthub.Client,
	runner *codexRunner,
	cfg *config,
	cursor bridge.CursorPos,
	tracker *activityTracker,
	journal *bridge.Journal,
	selfHandle string,
) {
	drainTimeout := cfg.SubprocessTimeout + time.Minute
	if drainTimeout <= time.Minute {
		drainTimeout = 6 * time.Minute // 最小バッファ
	}
	drainCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()

	slog.Info("[drain] graceful drain started (no compact — codex bridge)",
		"drain_timeout_s", drainTimeout.Seconds(),
	)

	msgs, err := client.GetMessages(drainCtx)
	if err != nil {
		slog.Warn("[drain] final get_messages failed", "err", err)
		return
	}

	var pending []agenthub.Message
	for _, m := range msgs {
		if m.Sender == selfHandle {
			// best-effort: 失敗は致命的でなく、次回 polling で再試行される
			_ = client.MarkAsRead(drainCtx, m.ID)
			continue
		}
		if cursor.Seen(m) {
			// best-effort: 失敗は致命的でなく、次回 polling で再試行される
			_ = client.MarkAsRead(drainCtx, m.ID)
			continue
		}
		// issue #336 #4: 内側 codex が先回りで返信済みの inbound は流さない
		if runner.innerReplied.has(m.ID) {
			slog.Warn("[drain] skipping already-replied-by-inner-codex message (issue #336)",
				"msg_id", m.ID, "from", m.Sender)
			_ = client.MarkAsRead(drainCtx, m.ID)
			continue
		}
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

	slog.Info("[drain] processing pending messages", "count", len(pending))
	for _, msg := range pending {
		if !bridge.ClaimForWake(drainCtx, client, cfg.Delivery == bridge.DeliveryPull, msg, "[drain]") {
			cursor = cursor.Advance(msg)
			bridge.SaveCursor(cursorFileTemplate, bridge.StateKey(cfg.Tenant, cfg.User), cursor)
			continue
		}
		if err := handleOne(drainCtx, client, runner, msg, cfg, tracker, journal); err != nil {
			slog.Error("[drain] handleOne error", "msg_id", msg.ID, "err", err)
		}
		cursor = cursor.Advance(msg)
		bridge.SaveCursor(cursorFileTemplate, bridge.StateKey(cfg.Tenant, cfg.User), cursor)
	}
	slog.Info("[drain] graceful drain completed")
}

// updateRootSessionAfterQuery は段 3 (issue #341) で query() の後に対応表を更新する。
//   - session ID を記録 (新規セッションの場合、codex は session ID を出力するが、現状取得していない。
//     TODO: readOutput() で session ID を抽出する処理を追加する)
//   - 累積 token を加算
//   - LastCompletedMsg を更新 (正常完了の場合のみ)
func updateRootSessionAfterQuery(runner *codexRunner, msg agenthub.Message) {
	if runner.currentRootResult == nil || runner.rootStore == nil {
		return
	}

	rootID := runner.currentRootResult.RootID
	entry := runner.rootStore.get(rootID)

	// token を加算 (usage.go。値が分からない便は 0)
	inputTokens := runner.lastUsage.InputTokens
	outputTokens := runner.lastUsage.OutputTokens
	entry.CumulativeTokens += inputTokens + outputTokens

	// LastUsedAt を更新
	entry.LastUsedAt = time.Now()

	// 正常完了の場合、LastCompletedMsg を更新
	if !runner.lastUsage.IsError {
		entry.LastCompletedMsg = msg.ID
	}

	// session ID を更新 (TODO: 現状は空のまま。readOutput() で session ID を抽出する処理を追加する)
	// entry.SessionID = ...

	runner.rootStore.update(rootID, entry)
	if err := runner.rootStore.save(); err != nil {
		slog.Warn("root session store: failed to save", "err", err)
	}
}
