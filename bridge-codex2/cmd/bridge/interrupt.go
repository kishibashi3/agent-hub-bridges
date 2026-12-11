// interrupt.go — 停止で中断した依頼への通知 (issue #337)
//
// 背景: 作業中に stop / restart すると、依頼は処理前に既読化済みなので再起動しても再配信されず、
// キャンセル起因の失敗にはエラーも返さない (#336 #2) ため、送り主への返信が 0 通になっていた。
// `agenthubctl stop` は SIGTERM の 5 秒後に SIGKILL するので、drain で作業を最後まで終わらせる
// こともできない。
//
// 対処 (約束 C1「1 依頼に 1 返信」・C4「停止・再起動で C1 を破らない」): 中断した依頼には
// 「停止で中断した」旨の通知を 1 通返す。
//   - キャンセル済みの ctx ではなく、キャンセルを切り離した新しい ctx (interruptNoticeTimeout)
//     で送る。SIGKILL までの 5 秒に収める
//   - journal を通す。送信に失敗したら次回起動時に replay され、その依頼への 1 通として届く
//   - 内側 codex が返信済みの依頼 (handleOne 側で判定) と、auto 返信への auto 返信は送らない
//   - 作業を再実行はしない。途中まで進んだ副作用 (GitHub への投稿等) を二重に起こしうるため
package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

// autoNoticePrefix は中断通知の先頭文字列。受信側の echo 判定 (autoReplyCommonPrefix) に掛かる。
const autoNoticePrefix = "(auto) " + bridgeType + " notice:"

// interruptNoticeTimeout は中断通知の送信に使う時間の上限 (agenthubctl stop の SIGKILL まで 5 秒)。
const interruptNoticeTimeout = 3 * time.Second

// interruptNoticeBody は中断通知の本文。
const interruptNoticeBody = autoNoticePrefix + " bridge の停止 (再起動) で、この依頼の作業を途中で中断しました。" +
	"結果は返りません。必要なら依頼を送り直してください。"

// detachInterruptNoticeBody は detach 便のターンの中断通知の本文 (issue #437)。
// 通常の依頼と異なり、便は次の起動で出し直される。
const detachInterruptNoticeBody = autoNoticePrefix + " bridge の停止 (再起動) で、便のターンを途中で中断しました。" +
	"次の起動で出し直します。送り直さないでください。"

// sendInterruptNotice は停止で中断した msg の送り主へ中断通知を 1 通送る。
func sendInterruptNotice(ctx context.Context, client *agenthub.Client, journal *bridge.Journal, msg agenthub.Message) {
	if isAutoErrorEcho(msg.Body) {
		slog.Warn("sendInterruptNotice: inbound is an auto reply — not sending interrupt notice (issue #337)",
			"msg_id", msg.ID, "from", msg.Sender)
		return
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptNoticeTimeout)
	defer cancel()
	if err := journalledSend(sendCtx, client, journal, msg.Sender, interruptNoticeBody, msg.ID); err != nil {
		slog.Warn("sendInterruptNotice: send failed — kept in journal for replay on next startup (issue #337)",
			"msg_id", msg.ID, "from", msg.Sender, "err", err)
		return
	}
	slog.Info("sendInterruptNotice: sent interrupt notice (issue #337)", "msg_id", msg.ID, "from", msg.Sender)
}

// sendDetachInterruptNotice は停止で中断した detach 便の送り主へ中断通知を 1 通送る (issue #437)。
// 通常の依頼と異なり、便は次の起動で出し直される。
func sendDetachInterruptNotice(ctx context.Context, client *agenthub.Client, journal *bridge.Journal, msg agenthub.Message) {
	if isAutoErrorEcho(msg.Body) {
		slog.Warn("sendDetachInterruptNotice: inbound is an auto reply — not sending interrupt notice (issue #437)",
			"msg_id", msg.ID, "from", msg.Sender)
		return
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptNoticeTimeout)
	defer cancel()
	if err := journalledSend(sendCtx, client, journal, msg.Sender, detachInterruptNoticeBody, msg.ID); err != nil {
		slog.Warn("sendDetachInterruptNotice: send failed — kept in journal for replay on next startup (issue #437)",
			"msg_id", msg.ID, "from", msg.Sender, "err", err)
		return
	}
	slog.Info("sendDetachInterruptNotice: sent detach interrupt notice (issue #437)", "msg_id", msg.ID, "from", msg.Sender)
}

// logShutdownInFlight は停止が掛かった時点で処理中だった便の扱いを 1 行で残す (issue #342)。
// この便は cursor を進め、再処理しない。内側が返信を出し終えていた場合の二重返信を避けるため。
// 送り主への返信は handleOne が中断通知 (issue #337) または内側の返信で済ませている。
func logShutdownInFlight(logPrefix string, msg agenthub.Message, handleErr error) {
	slog.Info(logPrefix+": in-flight message at shutdown — cursor advanced, will not be reprocessed (issue #342)",
		"msg_id", msg.ID, "from", msg.Sender, "handle_err", handleErr)
}

// logShutdownLeftUnread は停止で手を付けずに残したバッチ残りの便を 1 行で残す (issue #342)。
// MarkAsRead も cursor 前進もしていないので、drain か次回起動の catchup で処理される。
func logShutdownLeftUnread(logPrefix string, rest []agenthub.Message) {
	ids := make([]string, len(rest))
	for i, m := range rest {
		ids[i] = m.ID
	}
	slog.Info(logPrefix+": shutdown — leaving remaining batch messages unread for drain / next startup (issue #342)",
		"count", len(rest), "msg_ids", ids)
}

// unfinishedNoticeMaxCommands / unfinishedNoticeMaxCommandLen は通知に載せるコマンドの数と長さの上限。
const (
	unfinishedNoticeMaxCommands   = 3
	unfinishedNoticeMaxCommandLen = 200
)

// unfinishedNoticeBody は、終わっていないコマンドを残してターンが終わったときの通知の本文 (issue #397)。
// skippedLines > 0 の場合、完了を見落とした可能性があるため、文言を弱める (issue #433)。
func unfinishedNoticeBody(cmds []string, skippedLines int) string {
	var b strings.Builder
	if skippedLines > 0 {
		// 読み捨てがあった場合は断定しない文言 (issue #433)
		b.WriteString(autoNoticePrefix + " codex が終わっていないコマンドを残してターンを終えたようです。" +
			"出力が上限を超えたため、一部を読み捨てました。止まったかどうか確認できなかった可能性があります。" +
			"依頼を送り直す前に、そのコマンドの結果が残っていないか確かめてください。\n確認が必要なコマンド:")
	} else {
		// 読み捨てがない場合は従来通りの断定文言
		b.WriteString(autoNoticePrefix + " codex が終わっていないコマンドを残してターンを終えたため、" +
			"そのコマンドは codex の終了と一緒に止まりました。結果は返りません。" +
			"返信で「流した」「後で送る」とあった作業は進んでいません。必要なら依頼を送り直してください。\n止まったコマンド:")
	}
	for i, c := range cmds {
		if i == unfinishedNoticeMaxCommands {
			fmt.Fprintf(&b, "\n- ほか %d 件", len(cmds)-i)
			break
		}
		// issue #433 Suggestion 3: 改行を空白に置き換えて、`- ...` の行を偽装できないようにする
		c = strings.ReplaceAll(strings.ReplaceAll(c, "\n", " "), "\r", " ")
		b.WriteString("\n- " + bridge.Truncate(c, unfinishedNoticeMaxCommandLen))
	}
	return b.String()
}

// sendUnfinishedNotice は、終わっていないコマンドを残してターンが終わった依頼の送り主へ
// 通知を 1 通送る (issue #397)。skippedLines は読み捨てた行数 (issue #433)。
func sendUnfinishedNotice(ctx context.Context, client *agenthub.Client, journal *bridge.Journal, msg agenthub.Message, cmds []string, skippedLines int) {
	if isAutoErrorEcho(msg.Body) {
		return
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptNoticeTimeout)
	defer cancel()
	if err := journalledSend(sendCtx, client, journal, msg.Sender, unfinishedNoticeBody(cmds, skippedLines), msg.ID); err != nil {
		slog.Warn("sendUnfinishedNotice: send failed — kept in journal for replay on next startup (issue #397)",
			"msg_id", msg.ID, "from", msg.Sender, "err", err)
		return
	}
	slog.Info("sendUnfinishedNotice: sent unfinished-command notice (issue #397)",
		"msg_id", msg.ID, "from", msg.Sender, "commands", len(cmds), "skipped_lines", skippedLines)
}
