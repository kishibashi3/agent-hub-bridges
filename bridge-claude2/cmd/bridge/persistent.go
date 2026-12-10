// persistent.go — 永続化タスク (完了宣言まで起こし続ける仕組み) の実装
//
// issue #252: bridge が task 開始時に UUID v4 を発行し、inner claude に渡す。
// inner claude は完了時に `[TASK_COMPLETE:$uuid]` マーカーを stdout に出力する。
// bridge はマーカーを検知して翻訳し、hub へ送信する。
//
// 歯止め:
//   - 最大ターン数: デフォルト 50 (環境変数 PERSISTENT_MAX_TURNS で変更可能)
//   - 時間予算: デフォルト 60 分 (環境変数 PERSISTENT_TIME_BUDGET_MINUTES で変更可能)
//   - 予算超過時: L1 エスカレーション (hub へ send_message)
//
// 進捗なし検出は実装しない (推論依存を排除)。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

const (
	// defaultPersistentMaxTurns は永続化タスクのデフォルト最大ターン数。
	defaultPersistentMaxTurns = 50
	// defaultPersistentTimeBudgetMinutes は永続化タスクのデフォルト時間予算（分）。
	defaultPersistentTimeBudgetMinutes = 60
)

// errQueryFailedButAlreadyReplied は query が失敗したが inner session が既に返信済みのため
// auto error reply を送信しないことを示すエラー (issue #264)。
var errQueryFailedButAlreadyReplied = errors.New("query failed but inner session already replied")

// getPersistentMaxTurns は環境変数 PERSISTENT_MAX_TURNS から最大ターン数を読み取る。
// 未設定または不正な値の場合は defaultPersistentMaxTurns を返す。
func getPersistentMaxTurns() int {
	if s := os.Getenv("PERSISTENT_MAX_TURNS"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			return v
		}
	}
	return defaultPersistentMaxTurns
}

// getPersistentTimeBudget は環境変数 PERSISTENT_TIME_BUDGET_MINUTES から時間予算を読み取る。
// 未設定または不正な値の場合は defaultPersistentTimeBudgetMinutes 分を返す。
func getPersistentTimeBudget() time.Duration {
	if s := os.Getenv("PERSISTENT_TIME_BUDGET_MINUTES"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			return time.Duration(v) * time.Minute
		}
	}
	return defaultPersistentTimeBudgetMinutes * time.Minute
}

// enableCompletionMarker は完了マーカー機能が有効かどうかを返す。
// SDK 側でプロトコル仕様が確定するまで、この機能は feature flag で無効化される。
// 環境変数 ENABLE_PERSISTENT_TASK_COMPLETION_MARKER=true で有効化。
func enableCompletionMarker() bool {
	return os.Getenv("ENABLE_PERSISTENT_TASK_COMPLETION_MARKER") == "true"
}

// taskCompletionMarker は inner claude が完了時に出力するマーカーの prefix。
// SDK 仕様 (agent-hub-sdk PR #96): "TASK_COMPLETION_UUID: <uuid>"
const taskCompletionMarker = "TASK_COMPLETION_UUID:"

// cleanInitialPrompt は initialPrompt から既存の完了マーカー指示を除去する。
// 上流のメッセージに含まれる可能性がある TASK_COMPLETION_UUID 指示を削除して、
// UUID の混在による混乱を防ぐ (Phase 2 テスト issue: UUID mismatch 後の再出力失敗)。
func cleanInitialPrompt(prompt string) string {
	// 【永続化タスク (issue #252)】セクション全体を削除
	// パターン: 【永続化タスク ... から次の【または文末まで
	persistentTaskPattern := regexp.MustCompile(`(?s)【永続化タスク \(issue #252\)】.*?(?:【|$)`)
	cleaned := persistentTaskPattern.ReplaceAllString(prompt, "")

	// 残った TASK_COMPLETION_UUID: 行を削除
	uuidLinePattern := regexp.MustCompile(`(?m)^.*TASK_COMPLETION_UUID:.*$\n?`)
	cleaned = uuidLinePattern.ReplaceAllString(cleaned, "")

	// 末尾の余分な改行を整理
	cleaned = strings.TrimRight(cleaned, "\n") + "\n"

	return cleaned
}

// queryRunner は claude に query を送信するインターフェース。
// テスト時にモック可能にするために定義。
type queryRunner interface {
	query(ctx context.Context, prompt, sessionID, resumeSessionID string, tracker *activityTracker) (queryUsage, error)
}

// runPersistentTask は永続化タスクを実行する。
// 完了マーカーが検出されるまで、または歯止め (50ターン / 60分) に当たるまで、
// claude に prompt を繰り返し送信する。
//
// 歯止めに当たった場合は L1 エスカレーション (hub へ send_message) を行う。
func runPersistentTask(
	ctx context.Context,
	client *agenthub.Client,
	runner queryRunner,
	msg agenthub.Message,
	initialPrompt string,
	cfg *config,
	tracker *activityTracker,
	journal *Journal,
) error {
	// Phase 2 テスト issue: UUID mismatch 後の再出力失敗
	// 上流メッセージに含まれる可能性がある完了マーカー指示を削除して、UUID の混在を防ぐ
	initialPrompt = cleanInitialPrompt(initialPrompt)

	// issue #395: detach で切り離した処理の便を、この依頼主のセッションに返すため
	// (handleOne は runPromptReport を通らないので、ここでも載せる)
	ctx = withInbound(ctx, msg.Sender, msg.ID)

	// 環境変数から設定を読み取る（テスト時に t.Setenv で変更可能にするため）
	maxTurns := getPersistentMaxTurns()
	timeBudget := getPersistentTimeBudget()
	deadline := time.Now().Add(timeBudget)

	// issue #252: 完了マーカー機能は SDK 仕様確定まで feature flag で無効化
	var taskUUID, marker string
	markerEnabled := enableCompletionMarker()

	// issue #393: 返信も既読化もせずにターンを終えたら Stop フックで 1 回だけ差し戻す。
	// 完了マーカーが有効な間は、返信前の途中ターンや返信済みの後続ターンまで差し戻してしまうので載せない
	// (返信の確認は query ごとで、ターンをまたいで引き継がれない)。
	queryCtx := ctx
	if !markerEnabled {
		queryCtx = withReplyCheck(ctx, msg.ID, msg.Sender)
	}

	if markerEnabled {
		taskUUID = agenthub.GenerateTaskUUID()
		// SDK 仕様 (agent-hub-sdk PR #96): "TASK_COMPLETION_UUID: <uuid>" 形式
		marker = taskCompletionMarker + " " + taskUUID
		slog.Info("[persistent] starting task with completion marker",
			"task_uuid", taskUUID,
			"msg_id", msg.ID,
			"max_turns", maxTurns,
			"time_budget_m", timeBudget.Minutes(),
			"deadline", deadline.Format(time.RFC3339),
		)
	} else {
		slog.Info("[persistent] starting task (completion marker disabled)",
			"msg_id", msg.ID,
			"max_turns", maxTurns,
			"time_budget_m", timeBudget.Minutes(),
			"deadline", deadline.Format(time.RFC3339),
		)
	}

	// issue #514: 継続ターンは前のターンの CLI session を --resume で引き継ぐ。
	// session はこの関数のローカル変数にだけ持つ。どの経路で抜けても次のタスクからは参照できない。
	// 継続ターンがあるのは完了マーカーが有効なときだけ。
	resumeEnabled := markerEnabled && enableTaskResume()
	var session taskSession

	// issue #547: この席の未回収の detach を journal から照合して引き継ぐ。
	// 打ち切られた前のタスクが起動した処理を、新しいタスクが知らずに重ねて起動しないように。
	var adoptedText string             // 引き継いだ detach の文。最初のターンの prompt にだけ載せる (#551)
	var claimedDetaches []detachNotice // 結果を prompt に載せたが、まだ claude に渡せていないもの
	var detachFollowup string          // 待っていた detach の結果。次のターンの prompt に足す
	if cfg != nil && cfg.DetachDir != "" {
		claimedDetaches, adoptedText = adoptDetaches(cfg.DetachDir, msg.Sender, msg.ID, time.Now())
	}
	// claude に渡しきれないまま抜ける経路 (予算超過・query エラー・取り消し) では、claim した印を必ず外して
	// 通常の便で出し直す (#547 review)。渡せたら下で claimedDetaches を空にする。
	defer func() {
		if cfg != nil && cfg.DetachDir != "" {
			releaseDetaches(cfg.DetachDir, claimedDetaches)
		}
	}()
	var detachWaitedTotal time.Duration // このタスクが detach を待った累計 (上限 detachWaitMax)

	// 初回 prompt
	var prompt string
	if markerEnabled {
		// SDK 仕様 (agent-hub-sdk PR #96): "TASK_COMPLETION_UUID: <uuid>" 形式
		prompt = fmt.Sprintf("%s\n\n"+
			"【永続化タスク (issue #252)】この作業は完了まで継続します。"+
			"作業が終わったら、必ず以下のマーカーを出力してください:\n%s\n"+
			"このマーカーが出力されるまで、bridge は次のターンでプロンプトを送り続けます。",
			initialPrompt, marker)
	} else {
		prompt = fmt.Sprintf("%s\n\n"+
			"【永続化タスク (issue #252)】この作業は完了まで継続します。"+
			"bridge は最大 %d ターン、または %d 分まで実行を継続します。",
			initialPrompt, maxTurns, int(timeBudget.Minutes()))
	}

	if adoptedText != "" {
		prompt += "\n\n" + adoptedText
	}

	for turn := 0; turn < maxTurns && time.Now().Before(deadline); turn++ {
		resumeID := session.id
		if turn > 0 {
			// 2回目以降は継続プロンプト
			// issue #252 (Phase 2 テスト結果): 元のタスク内容を含めて、UUID mismatch 後の再出力を可能にする
			if resumeID != "" {
				// issue #514: resume で文脈が戻るので元のタスクは付けない
				prompt = resumedTurnPrompt(turn+1, maxTurns, marker)
			} else if markerEnabled {
				// SDK 仕様 (agent-hub-sdk PR #96): "TASK_COMPLETION_UUID: <uuid>" 形式
				prompt = fmt.Sprintf(
					"【継続ターン %d / %d】\n\n"+
						"元のタスク:\n%s\n\n"+
						"作業を続けてください。作業が終わったら、必ず以下の完了マーカーを**正確に**出力してください:\n%s\n\n"+
						"注意: このマーカーの UUID を正確に出力することが重要です。"+
						"前のターンで異なる UUID を出力した場合は、今回は上記の正しい UUID を出力してください。"+
						"このマーカーが検出されるまで、タスクは継続します。",
					turn+1, maxTurns, initialPrompt, marker)
			} else {
				prompt = fmt.Sprintf(
					"【継続ターン %d / %d】\n\n"+
						"元のタスク:\n%s\n\n"+
						"作業を続けてください。",
					turn+1, maxTurns, initialPrompt)
			}
		}

		if turn > 0 && detachFollowup != "" {
			prompt += detachFollowup // issue #547 (消すのは次の待ちの前。resume 失敗の再試行でも載せ直す)
		}

		slog.Info("[persistent] turn starting",
			"turn", turn+1,
			"max_turns", maxTurns,
			"remaining_time_s", fmt.Sprintf("%.0f", time.Until(deadline).Seconds()),
		)

		// ctx がキャンセル済みなら中断 (issue #337)
		// Done() チャネルが閉じているかをチェックする。Err() だけだと stoppedCtx (テスト用の特別な ctx) で
		// 誤動作する。stoppedCtx は Err() が non-nil だが Done() は閉じていないため、query を呼ぶべき。
		select {
		case <-ctx.Done():
			slog.Info("[persistent] task interrupted by context cancellation",
				"task_uuid", taskUUID, "turn", turn+1, "err", ctx.Err())
			return ctx.Err()
		default:
		}

		// runner.query を呼び出して claude に問い合わせ
		usage, err := runner.query(queryCtx, prompt, msg.Sender, resumeID, tracker)
		if resumeEnabled {
			slog.Info("[persistent] turn session",
				"task_uuid", taskUUID, "turn", turn+1,
				"resume_session_id", resumeID, "session_id", usage.SessionID,
				// CLI が返した生の値。span の cost_usd は下で差分に直す
				"total_cost_usd", formatCost(usage.TotalCostUSD))
			// resume したターンの cost は session の累計で返るので、このターンの分に直す
			usage.TotalCostUSD = session.observe(resumeID, usage)
		}
		// issue #267: telemetry span は query 成否に関わらず emit する
		emitSpan(msg.ID, cfg.Model, usage)
		// issue #264: inner session が他の inbound に返信/既読化した場合、次の GetMessages で
		// 再 dispatch されないように記録する (runner が *claudeRunner の場合のみ)
		if cr, ok := runner.(*claudeRunner); ok {
			recordInnerHandled(cr, msg.ID, usage.InnerHandledIDs)
		}

		// issue #514: resume が始まらなかった (assistant イベントの前に失敗した) ときは、同じターンを
		// fresh で 1 回だけやり直す。assistant イベントの後の失敗はツールを実行済みの可能性があるので
		// やり直さない。停止と usage limit は fresh でも同じなので、下の通常のエラー処理に進む。
		// SubprocessTimeout もやり直さない。やり直すと 1 ターンでタイムアウトの時間を 2 回使う (issue #517)。
		if err != nil && resumeID != "" && !usage.AssistantReceived &&
			ctx.Err() == nil && !errors.Is(err, errSubprocessTimeout) &&
			detectLimit(err, time.Now()) == nil {
			slog.Warn("[persistent] resume failed, falling back to fresh",
				"task_uuid", taskUUID, "turn", turn+1, "resume_session_id", resumeID, "err", err)
			session = taskSession{}
			turn-- // ターン数は消費しない。時間予算の判定はそのまま効く
			continue
		}

		if err != nil {
			// query エラー時は err を返して、呼び出し側で通常のエラーハンドリング (auto error reply) を行う。
			// L1 エスカレーションは予算超過時のみ発生させる。
			// これにより auto reply の cooldown が正常に働く (issue #267)。
			slog.Error("[persistent] query error", "task_uuid", taskUUID, "turn", turn+1, "err", err)
			// issue #264/#266: inner session が処理中 inbound (msg.ID) への返信を既に確認済みなら
			// auto error reply を送信しない (二重送信防止)。errQueryFailedButAlreadyReplied を返すことで
			// handleOne 側の sendAutoErrorReply をスキップする。
			if usage.repliedTo(msg.ID) {
				slog.Warn("[persistent] query error but inner session already replied — "+
					"skipping auto error reply to avoid duplicate (issue #264)",
					"msg_id", msg.ID, "turn", turn+1)
				return errQueryFailedButAlreadyReplied
			}
			// issue #337: ctx がキャンセル済みの場合は ctx.Err() を返す (interrupt notice 送信のため)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// issue #268: limit error を検出して limitReachedError を返す (休眠指示のため)
			if lim := detectLimit(err, time.Now()); lim != nil {
				return lim
			}
			return err
		}

		// このターンの prompt に載せた detach の結果は claude に渡った
		claimedDetaches = nil

		// 完了マーカーを検出したか確認（feature flag が有効の場合のみ）
		if markerEnabled {
			if usage.CompletionMarkerUUID != "" {
				if usage.CompletionMarkerUUID == taskUUID {
					slog.Info("[persistent] task completed successfully",
						"task_uuid", taskUUID,
						"turn", turn+1,
						"elapsed_s", fmt.Sprintf("%.0f", time.Since(deadline.Add(-timeBudget)).Seconds()),
					)
					return nil
				}
				// UUID が一致しない場合は警告
				slog.Warn("[persistent] completion marker UUID mismatch — ignoring",
					"expected", taskUUID, "got", usage.CompletionMarkerUUID, "turn", turn+1)
			}
			// issue #547: このタスクが流した detach が走行中なら、再プロンプトせず終わるのを待つ。
			// 待つ間はターンを使わず、時間予算も止める。結果は次のターンの prompt に載せる。
			claimedDetaches, detachFollowup = nil, ""
			// 次のターンが無い (ターン数・時間予算とも) ときは claim しない。渡せない結果を握って失わないため。
			if cfg != nil && cfg.DetachDir != "" && turn+1 < maxTurns && time.Now().Before(deadline) {
				got, waited := settleDetaches(ctx, cfg.DetachDir, msg.Sender, msg.ID, detachWaitMax-detachWaitedTotal)
				detachWaitedTotal += waited
				deadline = deadline.Add(waited)
				claimedDetaches = got
				detachFollowup = detachResultsPrompt(got, cfg.DetachDir, time.Now())
			}
		} else {
			// 完了マーカー機能が無効の場合は、query が成功したら終了する。
			// ただし、issue #337: ctx がキャンセルされていて inner session が返信していない場合は
			// interrupt notice を送信する必要があるため、ctx.Err() と usage.repliedTo() をチェックする。
			if ctx.Err() != nil && !usage.repliedTo(msg.ID) {
				// ctx がキャンセルされているが inner session は返信していない → interrupt notice を送信
				// handleOne で処理するため ctx.Err() を返す
				return ctx.Err()
			}
			// issue #395: result の後も claude が終わらず止めた場合、依頼主に知らせる
			if usage.TerminatedAfterResult {
				sendTerminatedNotice(ctx, client, journal, msg)
			}
			// 通常の成功終了
			slog.Info("→ message processed", "msg_id", msg.ID, "from", msg.Sender)
			return nil
		}
	}

	// 予算超過: L1 エスカレーション
	exhaustedReason := "unknown"
	if time.Now().After(deadline) {
		exhaustedReason = fmt.Sprintf("time budget exhausted (%.0f minutes)", timeBudget.Minutes())
	} else {
		exhaustedReason = fmt.Sprintf("max turns exhausted (%d turns)", maxTurns)
	}

	logFields := []interface{}{"reason", exhaustedReason}
	if markerEnabled {
		logFields = append(logFields, "task_uuid", taskUUID)
	}
	slog.Warn("[persistent] task budget exhausted — escalating to L1", logFields...)

	return escalateToL1(ctx, client, journal, msg, taskUUID, maxTurns, exhaustedReason)
}

// escalateToL1 は永続化タスクが予算超過した際に L1 (hub の上位層) へエスカレーションする。
// hub へ send_message で通知を送信する。
func escalateToL1(
	ctx context.Context,
	client *agenthub.Client,
	journal *Journal,
	msg agenthub.Message,
	taskUUID string,
	turns int,
	reason string,
) error {
	var escalationMsg string
	if taskUUID != "" {
		escalationMsg = fmt.Sprintf(
			"[L1 エスカレーション] 永続化タスクが予算超過しました。\n"+
				"- task_uuid: %s\n"+
				"- ターン数: %d\n"+
				"- 理由: %s\n"+
				"- 元メッセージ ID: %s",
			taskUUID, turns, reason, msg.ID,
		)
	} else {
		escalationMsg = fmt.Sprintf(
			"[L1 エスカレーション] 永続化タスクが予算超過しました。\n"+
				"- ターン数: %d\n"+
				"- 理由: %s\n"+
				"- 元メッセージ ID: %s\n"+
				"（注: 完了マーカー機能は無効化されています）",
			turns, reason, msg.ID,
		)
	}

	logFields := []interface{}{
		"turns", turns,
		"reason", reason,
		"msg_id", msg.ID,
	}
	if taskUUID != "" {
		logFields = append(logFields, "task_uuid", taskUUID)
	}
	slog.Error("[persistent] L1 escalation", logFields...)

	// journalled send で hub へ通知
	if err := journalledSend(ctx, client, journal, msg.Sender, escalationMsg, msg.ID); err != nil {
		slog.Error("[persistent] L1 escalation send failed", "err", err)
		return fmt.Errorf("L1 escalation send failed: %w", err)
	}

	return fmt.Errorf("persistent task budget exhausted: %s", reason)
}
