// delivery.go — 便の受け取り方 (issue #562)
//
// push (既定): bridge が便を取り、claim (既読) して、本文を prompt に埋めて codex に渡す (従来)。
// pull: bridge は起こすだけ。便の本文は載せず、席 (内側の codex) が get_messages で引き、
// 対応した便だけを mark_as_read(message_ids) で既読にする。
//
// codex2 には claim の仕組みが無く、便は handleOne の前に MarkAsRead 済み (issue #176)。それが pull でも起動元の便の claim になる。
// 同じ handle の bridge は 1 本を運用で担保する (server 側の予約は足さない)。
// mark_as_read(all=true) を止める仕組み (claude2 の PreToolUse hook 相当) は codex2 には無い。prompt で使わないよう指示するだけ。
package main

import (
	"fmt"
	"os"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

// deliveryMode は便の受け取り方。
type deliveryMode string

const (
	deliveryPush deliveryMode = "push"
	deliveryPull deliveryMode = "pull"
)

// deliveryEnv は -delivery を指定しなかったときに見る env (issue #562)。
const deliveryEnv = "AGENT_HUB_DELIVERY"

// resolveDelivery は -delivery を解決する。
// 優先順位: フラグ (指定したとき) > AGENT_HUB_DELIVERY env > push (既定 = 従来の配達)。
func resolveDelivery(flagSet bool, flagVal string) (deliveryMode, error) {
	raw := flagVal
	src := "-delivery"
	if !flagSet {
		raw = os.Getenv(deliveryEnv)
		src = deliveryEnv
		if raw == "" {
			return deliveryPush, nil
		}
	}
	switch deliveryMode(raw) {
	case deliveryPush, deliveryPull:
		return deliveryMode(raw), nil
	}
	return "", fmt.Errorf("%s %q: must be push or pull", src, raw)
}

// formatWakePrompt は pull のときに codex に渡す起こす文面を組む (issue #562)。
// 便の本文は載せない。載せるのは起動元の便の ID・送信者・送信時刻だけ。
// 起動元の便は claim で既読になっているので get_messages には出ない。本文は get_thread で取る。
func formatWakePrompt(selfHandle string, msg agenthub.Message, footer string, now time.Time) string {
	base := fmt.Sprintf(
		"あなたは agent-hub の peer worker `%s` として動いています。\n"+
			"agent-hub に未読の便があります。この prompt には便の本文を載せていません。\n"+
			"起動元の便: ID `%s`、送信者 %s\n"+
			"%s"+
			"\n手順:\n"+
			"1. 起動元の便の本文は `mcp__agent-hub__get_thread` で取り、必ず対応する (この便は bridge が既読にしてあるため get_messages には出ない。`newly_marked` の規則は当てない)。\n"+
			"2. ほかの未読は `mcp__agent-hub__get_messages` を `limit` 付きで引く (`limit` なしは全件を 1 回で返し、本文の切り詰めも効かない)。"+
			"`has_more` が true なら `next_cursor` で続きを引き、全部読んでから対応を決める。"+
			"届いた順に 1 通ずつ処理せず、後の便が前の便の指示を取り消している・済ませていることがあるので、まだ有効な便だけに対応する。"+
			"古くなった便は対応せずに既読にしてよい (既読にした旨を対応とみなす)。\n"+
			"3. 本文に `truncated: true` が付いた便は、`mcp__agent-hub__get_thread` で全文を取ってから読む (原寸は `body_bytes`)。\n"+
			"4. 手順 2 で引いた便は、処理する前に `mcp__agent-hub__mark_as_read` を `message_ids` で呼ぶ"+
			" (対応する便だけ。`all=true` は使わない。別の bridge が取った便まで既読になる)。`newly_marked` が true の便だけ処理し、"+
			"false の便は別の worker が取ったので処理しない。\n"+
			"5. 返答が必要なら `mcp__agent-hub__send_message` で送信者個人へ DM し、`caused_by` に対応した便の ID を設定する"+
			" (起動元の便への返答は `%s`。因果チェーン追跡 — issue #162)。team 宛 broadcast は避ける。",
		selfHandle,
		msg.ID, msg.Sender, formatSentAtLine(msg.Timestamp, now),
		msg.ID,
	)
	return base + detachGuidance + footerInstruction(footer)
}
