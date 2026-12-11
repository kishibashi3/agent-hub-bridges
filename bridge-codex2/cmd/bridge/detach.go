// detach.go — ターンを越えて走らせる処理を切り離し、終わったら記録を残す (issue #397)
//
// bridge-claude2 の detach.go (issue #395) の codex 版。関数名と記録の形式は揃えてある。
//
// bridge は依頼ごとに codex を終わらせる。codex はコマンドが終わる前にモデルがターンを終えると、
// codex の終了時にそのコマンドを止める。`&` / `nohup &` の子もコマンドごとに片付けられ、
// 残るのは setsid したものだけで、それも終わったことを誰にも知らせられない (#397 の実機確認)。
// そこで、ターンを越えて走らせたい処理は bridge 自身の `detach` サブコマンドで切り離す:
//
//	"$AGENT_HUB_BRIDGE_BIN" detach -- '<command>'
//
// detach は見届け役 (`detach-run`) を setsid で起動してすぐ戻る。見届け役は codex の
// プロセス木・プロセスグループの外にいるので、ターンが終わっても止められない。systemd の
// 環境では bridge の unit の外にも移る (detachscope.go、#502)。処理が
// 終わると (終了コードによらず) 終了の記録を書く。
//
// bridge は記録の置き場 (spool) を定期的に見て、終わった処理ごとに 1 回、その処理を流したときの
// 依頼主に宛てて codex を新しく起こす (= 便)。hub は自分宛の DM を受け付けないので、hub を
// 通さず bridge の中で差し込む。記録はファイルなので bridge が再起動しても失われない。
// 見届け役ごと消えた場合 (OOM kill 等) も「消えた」として届ける。
//
// 便のターンが処理を流したターンの会話を引き継いでいるとは限らない (文脈の段 none / thread は
// 毎回新しいセッション)。そこで、処理を流したときの依頼 (caused_by の ID) を hub の get_thread で
// 引き、元の依頼の本文を prompt に添える。引けなければ、引き方を prompt で指示する。
//
// spool のファイル (id ごと):
//
//	<id>.json      開始の記録 (bridge.DetachRecord)。detach が書く
//	<id>.log       処理の stdout / stderr (見届け役自身のエラーもここ)
//	<id>.done.json 終了の記録 (bridge.DetachResult)。見届け役が書く
//	<id>.notified  bridge が便を出した印 (空ファイル)。排他作成 (O_EXCL) で付けるので、respawn で
//	               新旧の bridge が重なっても便を出すのは片方だけ。停止で便のターンが中断された
//	               ときは外して、次の起動で出し直す
package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

// detachPollInterval は bridge が spool を見に行く間隔。
var detachPollInterval = 5 * time.Second

// deliverDetachNotices は終わった処理の便を 1 tick に 1 通だけ出す: 処理を流したときの依頼主に
// 宛てて codex を新しく起こす。runHubSession のループから呼ぶ (hub client と同じ goroutine)。
// 1 通に絞るのは、溜まった便を続けて流す間 hub の受信が待たされないようにするため。
//
// 便を出す前に印 (<id>.notified) を付ける。codex のターンが途中で落ちても同じ便を二度出さない
// (二重の作業より、依頼主への自動エラー返信・中断通知で知らせる方を取る)。停止 (SIGTERM) で
// 便のターンが返信なしに中断されたときは印を外し、次の起動で出し直す。
// (codex2 には bridge-claude2 の limit 休眠が無いので、休眠で外す経路は無い。)
//
// 印を付けた後、codex を起こす前に bridge がクラッシュ (SIGKILL・OOM 等) した場合は外す機会が
// 無く、その便は出ない。出力と終了の記録は spool に残る。
func deliverDetachNotices(
	ctx context.Context,
	cfg *config,
	client *agenthub.Client,
	runner *codexRunner,
	tracker *activityTracker,
	journal *bridge.Journal,
) {
	bridge.DeliverDetachNotices(ctx, cfg.DetachDir, codexNoticeSink{
		cfg: cfg, client: client, runner: runner, tracker: tracker, journal: journal,
	})
}

// codexNoticeSink は便 1 通を codex の新しいターンとして流す bridge.DetachNoticeSink。
type codexNoticeSink struct {
	cfg     *config
	client  *agenthub.Client
	runner  *codexRunner
	tracker *activityTracker
	journal *bridge.Journal
}

// DeliverNotice は印を付けた便 n を 1 通出す。処理を流したときの依頼主に宛てて codex を起こす。
func (s codexNoticeSink) DeliverNotice(ctx context.Context, n bridge.DetachNotice, unmark func()) (bool, error) {
	cfg := s.cfg
	id := n.Record.ID
	now := time.Now()
	msg := agenthub.Message{
		ID:        bridge.DetachNoticeMessageID(n),
		Sender:    n.Record.Session,
		To:        "@" + cfg.User,
		Body:      "[detach] " + id,
		CausedBy:  n.Record.CausedBy,
		Timestamp: now.UTC().Format(time.RFC3339Nano),
	}
	slog.Info("← detach notice (issue #397)",
		"id", id, "session", n.Record.Session, "caused_by", n.Record.CausedBy,
		"exit_code", bridge.DetachResultLabel(n), "lost", n.Lost)
	origin := bridge.FetchDetachOrigin(ctx, s.client, n.Record.CausedBy, cfg.ContextStage, cfg.ThreadContext)
	// issue #437: 中断通知の送信前に印を外す (SIGKILL までの 5 秒を稼ぐ)
	return runPromptReport(ctx, s.client, s.runner, msg,
		formatDetachPrompt("@"+cfg.User, n, origin, now, cfg.GitHubFooter, cfg.DetachDir), cfg, s.tracker, s.journal,
		unmark, true)
}

// formatDetachPrompt は便を受けた codex への prompt。originText は fetchDetachOrigin の結果。
// detachDir は spool の位置 (issue #437)。
func formatDetachPrompt(selfHandle string, n bridge.DetachNotice, originText string, now time.Time, footer string, detachDir string) string {
	r := n.Record
	causedBy := bridge.DetachNoticeMessageID(n)
	origin := fmt.Sprintf("%s からの依頼", r.Session)
	if r.CausedBy != "" {
		origin += fmt.Sprintf(" (message ID `%s`)", r.CausedBy)
	}
	base := fmt.Sprintf(
		"あなたは agent-hub の peer worker `%s` として動いています。\n"+
			"あなたが以前 `detach` で切り離して流した処理が終わりました (bridge からの便 — issue #397)。\n"+
			"この処理は %s の作業中に流したものです。"+
			"このターンは、処理を流したときの会話を引き継いでいるとは限りません。"+
			"何の作業の続きかは、下の「元の依頼」から判断してください。\n\n"+
			"%s\n"+
			"%s\n\n"+
			"結果を確かめて作業の続きを進め、結果や状況を "+
			"`mcp__agent-hub__send_message` で %s へ送ってください。\n"+
			"その際、`caused_by` に `%s` を設定してください (因果チェーン追跡 — issue #162)。\n"+
			"宛先 (to) は必ず `%s` を指定。team 宛 broadcast は避け、送信者個人へ DM で返すこと。",
		selfHandle, origin, bridge.DetachNoticeBody(n, now, detachDir), originText, r.Session, causedBy, r.Session,
	)
	return base + detachGuidance + footerInstruction(footer)
}

// detachGuidance は毎回の prompt に添える案内 (issue #397)。
const detachGuidance = "\n\n【ターンを越える処理 (issue #397)】このターンが終わると codex は止まり、" +
	"終わっていないコマンドも一緒に止まります (`&` や nohup で裏に回したものも止まります)。" +
	"このターンの中で終わらない処理は、次のように切り離して流してください。" +
	"終わると (終了コードによらず) 終了コード・出力の末尾を載せた便が届くので、続きはそこで進めます。" +
	"@scheduler で確認の便を予約する必要はありません。\n" +
	"  \"$AGENT_HUB_BRIDGE_BIN\" detach -- '<command>'"
