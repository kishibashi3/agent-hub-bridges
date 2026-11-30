// claim.go — 便を claude に渡す前の claim (二重起動時の二重処理の防止、issue #497 段階 1)
//
// hub の mark_as_read は newly_marked を返す。同じ handle の bridge が 2 本動いていても、
// 先に既読を付けた側だけが true を受け取るので、false の側は claude に渡さない。
//
// ただし false は「この呼び出しより前に既読だった」ことしか言わず、誰が付けたかは分からない。
// 自分 (この bridge と、それが起動した claude) が付けた既読まで他者の claim とみなすと、
// 未処理の便が返信なしで消える。そこで主を次のように分ける。
//
//   - limit 休眠の前に自分が MarkAsRead した便 (markedRead) → 自分
//   - 内側の claude が mark_as_read(all=true) を呼んだときに手元に残っていた便 → 自分
//     (all=true は ID を挙げないので innerHandled の skip に掛からず、従来は dispatch していた)。
//     all=true は別の bridge が取った便まで既読にするので hook.go で deny し、deny できたものは
//     数えない。ここに来るのは deny できずに実行されうるものだけ (issue #497 の回帰 A / B)
//   - 上のどれでもなく false → 他者。渡さない
//
// 取りこぼし側に倒さない (= 判断できないときは渡す):
//   - newly_marked を返さない古い hub → 従来どおり渡す
//   - mark_as_read がエラー (応答だけ失われた場合を含む) → 従来どおり渡す。
//     このとき他者が取っていれば二重処理になる。区別するには hub が claim の主を覚える必要がある (段階 2)
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

// claimTracker は自分側で付けた既読を覚える。claudeRunner が持ち、reconnect をまたいで共有する。
type claimTracker struct {
	// markAllCount は内側の claude の mark_as_read(all=true) を deny できなかった query の数。
	markAllCount atomic.Int64

	mu  sync.Mutex
	own map[string]struct{}
}

// addOwn は msgs を「既読になっていても自分側が付けたもの」として覚える。
func (t *claimTracker) addOwn(msgs []agenthub.Message) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.own == nil {
		t.own = map[string]struct{}{}
	}
	for _, m := range msgs {
		t.own[m.ID] = struct{}{}
	}
}

// takeOwn は id が自分側の既読かを返し、記録から消す。
func (t *claimTracker) takeOwn(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.own[id]
	delete(t.own, id)
	return ok
}

// claimMessage は msg を既読にし、claude に渡してよいかを返す。
// alreadyMine は呼び出し前に自分が MarkAsRead 済みの便 (limit 復帰時の deferred の先頭)。
func claimMessage(ctx context.Context, client *agenthub.Client, tracker *claimTracker,
	msg agenthub.Message, alreadyMine bool, logPrefix string) bool {
	ownMarked := tracker.takeOwn(msg.ID) || alreadyMine
	res, err := client.MarkAsReadResult(ctx, msg.ID)
	if err != nil {
		slog.Warn(logPrefix+": pre-process mark_as_read failed; claim owner unknown, dispatching; cursor will guard on retry",
			"msg_id", msg.ID, "err", err)
		return true
	}
	if res.NewlyMarked == nil || *res.NewlyMarked {
		return true
	}
	if ownMarked {
		slog.Info(logPrefix+": message was already marked as read by this bridge or its inner session, dispatching",
			"msg_id", msg.ID, "from", msg.Sender)
		return true
	}
	slog.Warn(logPrefix+": skipping message already claimed by another reader of the same handle",
		"msg_id", msg.ID, "from", msg.Sender)
	return false
}

// isMarkAsReadTool は plugin 同梱サーバー等、完全名が違う mark_as_read も拾う
// (hook.go の markAsReadMatcher と揃える)。
func isMarkAsReadTool(name string) bool {
	return strings.HasPrefix(name, "mcp__") && strings.HasSuffix(name, "__mark_as_read")
}

// isMarkAllAsRead は tool_use が mark_as_read(all=true) かを返す。
func isMarkAllAsRead(name string, raw []byte) bool {
	if !isMarkAsReadTool(name) {
		return false
	}
	var in struct {
		All json.RawMessage `json:"all"`
	}
	return json.Unmarshal(raw, &in) == nil && lenientBool("all", in.All)
}
