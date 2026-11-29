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
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

var (
	// persistentMaxTurns は永続化タスクの最大ターン数。
	// 環境変数 PERSISTENT_MAX_TURNS で上書き可能 (デフォルト: 50)。
	persistentMaxTurns = 50
	// persistentTimeBudget は永続化タスクの時間予算。
	// 環境変数 PERSISTENT_TIME_BUDGET_MINUTES で上書き可能 (デフォルト: 60 分)。
	persistentTimeBudget = 60 * time.Minute
)

func init() {
	// 環境変数から persistentMaxTurns を読み取る
	if s := os.Getenv("PERSISTENT_MAX_TURNS"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			persistentMaxTurns = v
			slog.Info("persistent: MaxTurns overridden by env", "value", v)
		} else {
			slog.Warn("persistent: invalid PERSISTENT_MAX_TURNS, using default", "value", s, "default", persistentMaxTurns)
		}
	}

	// 環境変数から persistentTimeBudget を読み取る
	if s := os.Getenv("PERSISTENT_TIME_BUDGET_MINUTES"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			persistentTimeBudget = time.Duration(v) * time.Minute
			slog.Info("persistent: TimeBudget overridden by env", "minutes", v)
		} else {
			slog.Warn("persistent: invalid PERSISTENT_TIME_BUDGET_MINUTES, using default", "value", s, "default_minutes", 60)
		}
	}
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

// uuidV4Pattern は UUID v4 のバリデーション用正規表現。
// 形式: xxxxxxxx-xxxx-4xxx-[89ab]xxx-xxxxxxxxxxxx
// SDK 仕様に合わせて大文字小文字を区別しない ((?i) フラグ)。
var uuidV4Pattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// completionMarkerPattern は出力内の完了マーカー "TASK_COMPLETION_UUID:" に続く UUID を抽出する正規表現。
// SDK 仕様に合わせてマーカーの後に空白を許容し、UUID を抽出する。
var completionMarkerPattern = regexp.MustCompile(`(?i)TASK_COMPLETION_UUID:\s*([0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})`)

// generateTaskUUID は永続化タスク用の UUID v4 を生成する。
func generateTaskUUID() string {
	return uuid.New().String()
}

// validateUUIDv4 は UUID v4 として正しい形式かを検証する。
// garbage 文字列を排除するため、RFC 4122 の UUID v4 形式に厳密に合致することを要求する。
func validateUUIDv4(s string) bool {
	return uuidV4Pattern.MatchString(s)
}

// extractCompletionUUID は出力行からタスク完了マーカーの UUID を抽出する。
// マーカーが見つからないか UUID が不正な場合は空文字列を返す。
// SDK 仕様 (agent-hub-sdk PR #96): "TASK_COMPLETION_UUID: <uuid>" 形式。
func extractCompletionUUID(output string) string {
	matches := completionMarkerPattern.FindStringSubmatch(output)
	if len(matches) < 2 {
		return ""
	}

	candidateUUID := strings.ToLower(matches[1])
	if !validateUUIDv4(candidateUUID) {
		slog.Warn("persistent: invalid UUID v4 in completion marker — ignoring", "candidate", candidateUUID)
		return ""
	}
	return candidateUUID
}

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
	query(ctx context.Context, prompt, sessionID string, tracker *activityTracker) (queryUsage, error)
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

	deadline := time.Now().Add(persistentTimeBudget)

	// issue #252: 完了マーカー機能は SDK 仕様確定まで feature flag で無効化
	var taskUUID, marker string
	markerEnabled := enableCompletionMarker()

	if markerEnabled {
		taskUUID = generateTaskUUID()
		// SDK 仕様 (agent-hub-sdk PR #96): "TASK_COMPLETION_UUID: <uuid>" 形式
		marker = taskCompletionMarker + " " + taskUUID
		slog.Info("[persistent] starting task with completion marker",
			"task_uuid", taskUUID,
			"msg_id", msg.ID,
			"max_turns", persistentMaxTurns,
			"time_budget_m", persistentTimeBudget.Minutes(),
			"deadline", deadline.Format(time.RFC3339),
		)
	} else {
		slog.Info("[persistent] starting task (completion marker disabled)",
			"msg_id", msg.ID,
			"max_turns", persistentMaxTurns,
			"time_budget_m", persistentTimeBudget.Minutes(),
			"deadline", deadline.Format(time.RFC3339),
		)
	}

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
			initialPrompt, persistentMaxTurns, int(persistentTimeBudget.Minutes()))
	}

	for turn := 0; turn < persistentMaxTurns && time.Now().Before(deadline); turn++ {
		if turn > 0 {
			// 2回目以降は継続プロンプト
			// issue #252 (Phase 2 テスト結果): 元のタスク内容を含めて、UUID mismatch 後の再出力を可能にする
			if markerEnabled {
				// SDK 仕様 (agent-hub-sdk PR #96): "TASK_COMPLETION_UUID: <uuid>" 形式
				prompt = fmt.Sprintf(
					"【継続ターン %d / %d】\n\n"+
						"元のタスク:\n%s\n\n"+
						"作業を続けてください。作業が終わったら、必ず以下の完了マーカーを**正確に**出力してください:\n%s\n\n"+
						"注意: このマーカーの UUID を正確に出力することが重要です。"+
						"前のターンで異なる UUID を出力した場合は、今回は上記の正しい UUID を出力してください。"+
						"このマーカーが検出されるまで、タスクは継続します。",
					turn+1, persistentMaxTurns, initialPrompt, marker)
			} else {
				prompt = fmt.Sprintf(
					"【継続ターン %d / %d】\n\n"+
						"元のタスク:\n%s\n\n"+
						"作業を続けてください。",
					turn+1, persistentMaxTurns, initialPrompt)
			}
		}

		slog.Info("[persistent] turn starting",
			"turn", turn+1,
			"max_turns", persistentMaxTurns,
			"remaining_time_s", fmt.Sprintf("%.0f", time.Until(deadline).Seconds()),
		)

		// ctx がキャンセル済みなら中断
		if ctx.Err() != nil {
			slog.Info("[persistent] task interrupted by context cancellation",
				"task_uuid", taskUUID, "turn", turn+1, "err", ctx.Err())
			return ctx.Err()
		}

		// runner.query を呼び出して claude に問い合わせ
		usage, err := runner.query(ctx, prompt, msg.Sender, tracker)
		// issue #267: telemetry span は query 成否に関わらず emit する
		emitSpan(msg.ID, cfg.Model, usage)

		if err != nil {
			// query エラー時は err を返して、呼び出し側で通常のエラーハンドリング (auto error reply) を行う。
			// L1 エスカレーションは予算超過時のみ発生させる。
			// これにより auto reply の cooldown が正常に働く (issue #267)。
			slog.Error("[persistent] query error", "task_uuid", taskUUID, "turn", turn+1, "err", err)
			return err
		}

		// 完了マーカーを検出したか確認（feature flag が有効の場合のみ）
		if markerEnabled {
			if usage.CompletionMarkerUUID != "" {
				if usage.CompletionMarkerUUID == taskUUID {
					slog.Info("[persistent] task completed successfully",
						"task_uuid", taskUUID,
						"turn", turn+1,
						"elapsed_s", fmt.Sprintf("%.0f", time.Since(deadline.Add(-persistentTimeBudget)).Seconds()),
					)
					// 完了通知を送信
					completionMsg := fmt.Sprintf(
						"[永続化タスク完了] タスクが正常に完了しました。\n"+
							"- task_uuid: %s\n"+
							"- ターン数: %d",
						taskUUID, turn+1,
					)
					_ = journalledSend(ctx, client, journal, msg.Sender, completionMsg, msg.ID)
					return nil
				}
				// UUID が一致しない場合は警告
				slog.Warn("[persistent] completion marker UUID mismatch — ignoring",
					"expected", taskUUID, "got", usage.CompletionMarkerUUID, "turn", turn+1)
			}
		} else {
			// 完了マーカー機能が無効の場合は、query が成功したら即座に終了する。
			// これにより、元の runPrompt と同じ動作になる (1ターンで終了)。
			slog.Info("→ message processed", "msg_id", msg.ID, "from", msg.Sender)
			return nil
		}
	}

	// 予算超過: L1 エスカレーション
	exhaustedReason := "unknown"
	if time.Now().After(deadline) {
		exhaustedReason = fmt.Sprintf("time budget exhausted (%.0f minutes)", persistentTimeBudget.Minutes())
	} else {
		exhaustedReason = fmt.Sprintf("max turns exhausted (%d turns)", persistentMaxTurns)
	}

	logFields := []interface{}{"reason", exhaustedReason}
	if markerEnabled {
		logFields = append(logFields, "task_uuid", taskUUID)
	}
	slog.Warn("[persistent] task budget exhausted — escalating to L1", logFields...)

	return escalateToL1(ctx, client, journal, msg, taskUUID, persistentMaxTurns, exhaustedReason)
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
