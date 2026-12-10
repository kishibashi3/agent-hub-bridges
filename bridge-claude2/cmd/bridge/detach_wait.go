// detach_wait.go — 永続タスクと detach の結び付け (issue #547)
//
// detach の終了の便は、通常の受信便と同じ 1 本のループ (runHubSession) で配送される。永続タスクが
// ループを占めている間は、便は後ろに並ぶ。さらに claude が「detach の結果待ち」でターンを終えると、
// 永続タスクのループは「進んでいない」と区別せず再プロンプトし、数秒おきにターンを使い切っていた。
//
// そこで永続タスクの中で、次を行う:
//
//  1. タスクの始めに、この席の未回収の detach を journal (spool) から照合して引き継ぐ (adoptDetaches)。
//     終了済みなら結果を渡し (便は出したことにする)、走行中なら id とコマンドを渡して、
//     結果の便の宛先をこのタスクに結び直す (待つ対象にはしない。同じコマンドを detach し直したときだけ待つ)。
//  2. 各ターンの後、このタスクが待つべき detach が走行中なら、再プロンプトせずに終わるのを待つ
//     (settleDetaches)。待つ間はターンを使わず、時間予算も止める。終わったら結果を次のターンの
//     prompt に載せる = 通常の受信便の後ろに並べずに、起動元のタスクへ届ける。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

// detachWaitPoll は待っている間に spool を見に行く間隔。
var detachWaitPoll = 2 * time.Second

// detachWaitMax は 1 つのタスクが detach を待てる時間の累計の上限。見届け役が生きたまま終わらない detach で、
// 席が際限なく塞がらないように。使い切ったら待つのをやめ、通常のターン消費に戻る。
var detachWaitMax = 4 * time.Hour

// ownedBy は n が、依頼 (session, msgID) から流した処理か。
func ownedBy(n detachNotice, session, msgID string) bool {
	return n.Record.Session == session && n.Record.CausedBy == msgID
}

// claimDetaches は ns のうち終わったものに「便を出した」印を付け、取れたものを返す。
// 印は排他作成なので、通常の便 (deliverDetachNotices) と二重にならない。
func claimDetaches(dir string, ns []detachNotice) []detachNotice {
	var got []detachNotice
	for _, n := range ns {
		if n.Running {
			continue
		}
		if err := markDetachNotified(dir, n.Record.ID); err != nil {
			continue
		}
		got = append(got, n)
	}
	return got
}

// releaseDetaches は claimDetaches で付けた印を外す (結果を渡せないまま中断したとき、通常の便で出し直すため)。
func releaseDetaches(dir string, ns []detachNotice) {
	for _, n := range ns {
		unmarkDetachNotified(dir, n.Record.ID)
	}
}

// adoptDetaches はタスクの始めに、この席の同じ依頼主の未回収の detach を引き継ぐ (#547)。
// 走行中のものは、結果の便がこのタスクに届くよう caused_by をこの依頼に結び直す。
// 終わったものは結果を claim して返す。返す text が "" でなければ prompt に足す。
func adoptDetaches(dir, session, msgID string, now time.Time) (claimed []detachNotice, text string) {
	if dir == "" {
		return nil, ""
	}
	// spool の dir が無い席は、まだ detach を起動していない = 引き継ぐものが無い。黙って戻る (#551)。
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, ""
	}
	unlock, err := lockDetachDir(dir)
	if err != nil {
		slog.Warn("[detach] adopt: lock failed", "err", err)
		return nil, ""
	}
	defer unlock()
	var running, finished []detachNotice
	for _, n := range scanUnnotifiedDetaches(dir, now) {
		if n.Record.Session != session {
			continue
		}
		if n.Running {
			if n.Record.CausedBy != msgID {
				n.Record.CausedBy = msgID
				n.Record.Adopted = true
				if err := writeJSONFile(detachRecordPath(dir, n.Record.ID), n.Record); err != nil {
					slog.Warn("[detach] adopt: re-point failed", "id", n.Record.ID, "err", err)
				}
			}
			running = append(running, n)
		} else {
			finished = append(finished, n)
		}
	}
	claimed = claimDetaches(dir, finished)
	if len(running) == 0 && len(claimed) == 0 {
		return nil, ""
	}
	var b strings.Builder
	b.WriteString("【前のタスクから引き継いだ detach (issue #547)】\n" +
		"この席で、同じ依頼主の作業中に `detach` で切り離した処理のうち、結果をまだ受け取っていないものです。" +
		"今の依頼と関係するなら結果を使い、同じ処理を `detach` で重ねて起動しないでください" +
		"(同じコマンドを同じ cwd で起動しても、走行中なら新しくは起動されません)。\n")
	for _, n := range running {
		fmt.Fprintf(&b, "\n- 走行中: detach id %s / cwd %s / command: %s / started_at %s\n  終わると結果がこのタスクに届く。今は待たない。この結果が要るなら、同じコマンドを同じ cwd で `detach` し直す (新しくは起動されず、タスクはターンを使わずに終わりを待つ)。要らないなら他の作業を進める (何もせずにターンを終えない)。\n",
			n.Record.ID, n.Record.Cwd, truncate(strings.Join(n.Record.Argv, " "), 300), n.Record.StartedAt)
	}
	for _, n := range claimed {
		fmt.Fprintf(&b, "\n- 終了済み:\n%s", n.body(now, dir))
	}
	return claimed, b.String()
}

// settleDetaches はターンの後に、依頼 (session, msgID) から流した走行中の detach が終わるのを待つ (#547)。
// 待つ間は claude を呼ばない (ターンを使わない)。終わったものは claim して返し、待った時間も返す
// (呼び出し側が時間予算に足す)。ctx が取り消されたら、claim したものは外して返す。
// maxWait はこの呼び出しで待てる上限 (タスク全体の残り)。0 以下なら待たず、終わったものだけ claim する。
func settleDetaches(ctx context.Context, dir, session, msgID string, maxWait time.Duration) (claimed []detachNotice, waited time.Duration) {
	if dir == "" {
		return nil, 0
	}
	start := time.Now()
	logged := false
	for {
		var mine, running []detachNotice
		for _, n := range scanUnnotifiedDetaches(dir, time.Now()) {
			if !ownedBy(n, session, msgID) {
				continue
			}
			mine = append(mine, n)
			// 引き継いだ detach は待たない (長く走る前の処理で、新しいタスクが止まらないように。#551)。
			// 終わっていれば、mine に入っているのでここで claim される。
			if n.Running && !n.Record.Adopted {
				running = append(running, n)
			}
		}
		// 終わった分があれば、他が走行中でも先に claim して返す (#547 (b): 1 本目の終了から 1 分以内に届ける)。
		// 残りは次のターンの後の settleDetaches で待つ。
		anyDone := len(mine) > len(running)
		if len(running) == 0 || anyDone || time.Since(start) >= maxWait {
			if len(mine) == 0 {
				return nil, time.Since(start)
			}
			got := claimDetaches(dir, mine)
			if len(got) > 0 {
				slog.Info("[detach] results handed to the originating task (issue #547)",
					"count", len(got), "msg_id", msgID, "waited_s", int(time.Since(start).Seconds()))
				return got, time.Since(start)
			}
			if len(running) == 0 || time.Since(start) >= maxWait {
				return got, time.Since(start)
			}
		}
		if !logged {
			ids := make([]string, 0, len(running))
			for _, n := range running {
				ids = append(ids, n.Record.ID)
			}
			slog.Info("[detach] task waits for its detach — no turns are spent while waiting (issue #547)",
				"msg_id", msgID, "detach_ids", ids)
			logged = true
		}
		select {
		case <-ctx.Done():
			return nil, time.Since(start)
		case <-time.After(detachWaitPoll):
		}
	}
}

// detachResultsPrompt は settleDetaches が返した結果を、次のターンの prompt に足す節にする。
func detachResultsPrompt(ns []detachNotice, dir string, now time.Time) string {
	if len(ns) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【detach の結果 (issue #547)】あなたが `detach` で切り離した処理が終わりました。結果を確かめて作業を続けてください。\n")
	for _, n := range ns {
		fmt.Fprintf(&b, "\n%s", n.body(now, dir))
	}
	return b.String()
}

// detachRecordPath は id の開始の記録のパス。
func detachRecordPath(dir, id string) string { return dir + "/" + id + ".json" }
