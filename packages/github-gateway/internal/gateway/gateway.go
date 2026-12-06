package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

const (
	// strayReplyInterval は `/` で始まらない便への返信の間隔 (送り主ごと)。
	// 毎回返すと、返信に返事をする LLM peer との間で往復が止まらなくなる。
	strayReplyInterval = 10 * time.Minute
	// clockSkew より先の時刻の依頼は期限の判定ができないので断る。
	clockSkew = 5 * time.Minute
	// writeTimeout は GitHub への書き込み 1 回の上限。停止の合図が来ても書き込みは待ち切る。
	writeTimeout = 45 * time.Second
)

var hiddenFooterHint = fmt.Sprintf("このまま投稿すると末尾の footer が正しく表示されません。本文の閉じていない HTML (<!--、<details> など) やコードブロックを閉じる、脚注を使わない、%d 字以内にする、のいずれかで直して送り直してください", maxPostRunes)

// Hub はゲートウェイが hub に要る操作。
type Hub interface {
	SendMessage(ctx context.Context, to, body, causedBy string) error
	MarkAsRead(ctx context.Context, msgID string) error
}

// Gateway は DM を 1 通ずつ受けて判定・実行・記録する。単一 goroutine から使う
// (書き込みは届いた順に 1 つずつになる)。
type Gateway struct {
	handle     string // "@github"
	policy     *Policy
	policyRepo string
	keys       KeyRing
	github     *GitHub
	audit      *Audit
	ttl        time.Duration
	now        func() time.Time
	strayAt    map[string]time.Time
}

// Check は起動時の検証 (設定・表・鍵) を行う。監査 DB には触らない。
func Check(ctx context.Context, cfg *Config, gh *GitHub) error {
	_, _, err := load(ctx, cfg, gh)
	return err
}

func load(ctx context.Context, cfg *Config, gh *GitHub) (*Policy, KeyRing, error) {
	policy, err := LoadPolicy(cfg.PolicyPath)
	if err != nil {
		return nil, nil, err
	}
	keys, err := LoadKeys(cfg, policy)
	if err != nil {
		return nil, nil, err
	}
	for owner, key := range keys {
		if err := gh.CheckKey(ctx, owner, key); err != nil {
			return nil, nil, fmt.Errorf("key %s for owner %s: %w", key.ID, owner, err)
		}
	}
	return policy, keys, nil
}

// New は起動時の検証を全部行う。1 つでも通らなければ error (中途半端な表で動かない)。
// handle は "@" 付き。
func New(ctx context.Context, cfg *Config, handle string, gh *GitHub) (*Gateway, error) {
	policy, keys, err := load(ctx, cfg, gh)
	if err != nil {
		return nil, err
	}
	audit, err := OpenAudit(cfg.AuditDB)
	if err != nil {
		return nil, err
	}
	g := &Gateway{
		handle: handle, policy: policy, policyRepo: cfg.PolicyRepo, keys: keys,
		github: gh, audit: audit, ttl: cfg.RequestTTL, now: time.Now, strayAt: map[string]time.Time{},
	}
	if err := g.recover(); err != nil {
		audit.Close()
		return nil, fmt.Errorf("audit recovery: %w", err)
	}
	return g, nil
}

// Close は監査を閉じる。
func (g *Gateway) Close() error { return g.audit.Close() }

// PolicySHA は読み込んだ表の識別子。
func (g *Gateway) PolicySHA() string { return g.policy.SHA }

// recover は前の起動が閉じ残した行を閉じる。running の行は unknown にし、再実行はしない (設計書 §3.5)。
// 有効期限を過ぎた queued の行は expired で断る。
func (g *Gateway) recover() error {
	if err := g.expireQueued(); err != nil {
		return err
	}
	judging, err := g.audit.judgingRows()
	if err != nil {
		return err
	}
	for _, id := range judging {
		if err := g.denyInterruptedJudging(id); err != nil {
			return err
		}
	}
	ids, err := g.audit.running()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := g.markInterrupted(id); err != nil {
			return err
		}
	}
	return nil
}

// expireQueued は有効期限を過ぎた queued の行を断りで閉じる。ゲートウェイ以外が依頼を既読に
// していると再配送されず、他に閉じる経路が無い。期限は受信時刻 (received_at) で測る。
//
// 返信は行に残す。ただし replyGiveUp より前に受けた行には残さない。op の無い行は
// `/` で始まらない便を含むので、返信は 1 回の起動につき送り主ごとに 1 通にする。返した送り主は
// strayAt に入れ、起動後の `/` で始まらない便にも strayReplyInterval の間は返さない。
func (g *Gateway) expireQueued() error {
	now := g.now()
	ids, err := g.audit.queuedBefore(now.Add(-g.ttl))
	if err != nil {
		return err
	}
	giveUp := stamp(now.Add(-replyGiveUp))
	for _, id := range ids {
		r, err := g.audit.get(id)
		if err != nil {
			return err
		}
		reply := deniedReply(r.op, r.target, reasonExpired, g.expiredHint())
		_, strayReplied := g.strayAt[r.from]
		switch {
		case r.receivedAt < giveUp:
			reply = ""
		case r.op != "":
		case strayReplied:
			reply = ""
		default:
			g.strayAt[r.from] = now
		}
		slog.Warn("request was still queued past its ttl; denying", "msg_id", id, "from", r.from,
			"op", r.op, "target", r.target, "reply", reply != "")
		role, _ := g.policy.Role(r.from)
		if err := g.audit.deny(id, reasonExpired, role, g.policy.SHA, reply, stamp(now)); err != nil {
			return err
		}
	}
	return nil
}

func (g *Gateway) expiredHint() string {
	return fmt.Sprintf("依頼の有効期限は %s です。状況を確かめてから送り直してください", g.ttl)
}

// denyInterruptedJudging は判定の最中に落ちた行を断りで閉じる。同じ本文をもう一度判定すると
// また落ちうるので、再判定しない。行は監査に残し、送り主には送り直しを促す。
func (g *Gateway) denyInterruptedJudging(msgID string) error {
	r, err := g.audit.get(msgID)
	if err != nil {
		return err
	}
	now := g.now()
	reply := deniedReply(r.op, r.target, reasonJudgeInterrupted,
		"判定の途中でゲートウェイが止まったため実行しません。本文を見直してから送り直してください")
	if r.receivedAt < stamp(now.Add(-replyGiveUp)) {
		reply = ""
	}
	role, _ := g.policy.Role(r.from)
	slog.Warn("request was interrupted while being judged; denying without rejudging",
		"msg_id", msgID, "from", r.from, "op", r.op, "target", r.target)
	return g.audit.deny(msgID, reasonJudgeInterrupted, role, g.policy.SHA, reply, stamp(now))
}

func (g *Gateway) markInterrupted(msgID string) error {
	r, err := g.audit.get(msgID)
	if err != nil {
		return err
	}
	slog.Warn("request was interrupted while running; marking unknown", "msg_id", msgID, "op", r.op, "target", r.target)
	return g.audit.finish(msgID, result{state: stateUnknown, detail: "interrupted while running"},
		unknownReply(r.op, r.target), stamp(g.now()))
}

// FlushReplies は監査に残っている未送の返信を送る。
func (g *Gateway) FlushReplies(ctx context.Context, hub Hub) {
	ids, err := g.audit.pendingReplies(g.now())
	if err != nil {
		slog.Error("audit: list pending replies", "err", err)
		return
	}
	for _, id := range ids {
		g.sendReply(ctx, hub, id)
	}
}

func (g *Gateway) sendReply(ctx context.Context, hub Hub, msgID string) {
	r, err := g.audit.get(msgID)
	if err != nil {
		slog.Error("audit: read row", "msg_id", msgID, "err", err)
		return
	}
	if r.reply == "" || r.repliedAt != "" {
		return
	}
	if err := hub.SendMessage(ctx, r.from, r.reply, msgID); err != nil {
		slog.Warn("reply failed; will retry", "msg_id", msgID, "to", r.from, "err", err)
		return
	}
	if err := g.audit.replied(msgID, stamp(g.now())); err != nil {
		slog.Error("audit: mark replied", "msg_id", msgID, "err", err)
	}
}

// Handle は 1 通を処理して既読にする。error を返したときは既読にしていない
// (監査に書けないなど)。呼び手は session を張り直して再配送を待つ。
func (g *Gateway) Handle(ctx context.Context, hub Hub, msg agenthub.Message) error {
	from := "@" + strings.TrimPrefix(msg.Sender, "@")
	// 受け付けるのは自分宛の DM だけ。team 宛・broadcast・自分の便は読み捨てる。
	if msg.To != g.handle || from == g.handle {
		return hub.MarkAsRead(ctx, msg.ID)
	}
	if err := g.process(ctx, from, msg); err != nil {
		return fmt.Errorf("process %s: %w", msg.ID, err)
	}
	g.sendReply(ctx, hub, msg.ID)
	return hub.MarkAsRead(ctx, msg.ID)
}

// process は依頼を監査の行にして、判定し、通れば実行する。返信は行に残すだけで送らない。
func (g *Gateway) process(ctx context.Context, from string, msg agenthub.Message) error {
	switch prev, err := g.audit.get(msg.ID); {
	case err == nil && prev.state == stateRunning:
		return g.markInterrupted(msg.ID)
	case err == nil && prev.state == stateJudging:
		return g.denyInterruptedJudging(msg.ID)
	case err == nil && prev.state != stateQueued:
		slog.Info("duplicate delivery; not executing again", "msg_id", msg.ID, "state", prev.state)
		return nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}

	slash := strings.HasPrefix(msg.Body, "/")
	ping := isPing(msg.Body)
	var cmd command
	switch {
	case ping:
		cmd = command{op: opPing}
	case slash:
		cmd = parseCommand(msg.Body)
	default:
		cmd = command{body: msg.Body, malformed: usage}
	}
	digest := sha256.Sum256([]byte(cmd.body))
	owner := cmd.owner
	if err := g.audit.insert(row{
		msgID: msg.ID, causedBy: msg.CausedBy, receivedAt: stamp(g.now()), from: from,
		op: cmd.op, owner: owner, repo: cmd.repo, target: cmd.target(),
		argsHash: fmt.Sprintf("sha256:%s len=%d", hex.EncodeToString(digest[:]), len(cmd.body)),
	}); err != nil {
		return err
	}

	role, isMember := g.policy.Role(from)
	now := func() string { return stamp(g.now()) }
	deny := func(reason, hint string) error {
		reply := deniedReply(cmd.op, cmd.target(), reason, hint)
		if !slash {
			if last, ok := g.strayAt[from]; ok && g.now().Sub(last) < strayReplyInterval {
				reply = ""
			} else {
				g.strayAt[from] = g.now()
			}
		}
		slog.Info("denied", "msg_id", msg.ID, "from", from, "op", cmd.op, "target", cmd.target(), "reason", reason)
		return g.audit.deny(msg.ID, reason, role, g.policy.SHA, reply, now())
	}

	// /ping 以外は、members に無ければ形を見る前に no-role (§3.1)
	if ping {
		return g.audit.allowWithoutWrite(msg.ID, role, g.policy.SHA, "pong", now())
	}
	if !isMember {
		return deny(reasonNoRole, "この handle には役がありません")
	}
	if cmd.owner == "" {
		return deny(reasonBadArgs, cmd.malformed)
	}
	if reason := g.policy.Judge(from, cmd.op, cmd.owner, cmd.repo, g.policyRepo); reason != "" {
		return deny(reason, "")
	}
	if !implementedOps[cmd.op] {
		return deny(reasonBadArgs, "この op はまだ実装していません。"+usage)
	}
	if cmd.malformed != "" {
		return deny(reasonBadArgs, cmd.malformed)
	}
	sent, err := time.Parse(time.RFC3339, msg.Timestamp)
	if err != nil {
		return deny(reasonExpired, "依頼の送信時刻が読めないため実行しません")
	}
	if age := g.now().Sub(sent); age > g.ttl || age < -clockSkew {
		return deny(reasonExpired, g.expiredHint())
	}
	// ここから先は本文の大きさに応じてメモリを使う。落ちたときに再判定しないよう、先に記録する
	if err := g.audit.judging(msg.ID); err != nil {
		return err
	}
	body := sanitizeBody(cmd.body)
	posted := withFooter(body.text, from)
	if !footerStaysVisible(posted, from) {
		return deny(reasonBadArgs, hiddenFooterHint)
	}
	key, ok := g.keys[cmd.owner]
	if !ok {
		return deny(reasonKeyUnavailable, "")
	}

	if err := g.audit.start(msg.ID, role, g.policy.SHA, key.ID, key.Scope, now()); err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	res := g.github.CommentIssue(writeCtx, key, cmd.owner, cmd.repo, cmd.number, posted)
	slog.Info("executed", "msg_id", msg.ID, "from", from, "op", cmd.op, "target", cmd.target(),
		"state", res.state, "http_status", res.httpStatus, "github_request_id", res.requestID, "url", res.url)
	return g.audit.finish(msg.ID, res, resultReply(cmd, res, body.removed), now())
}

func deniedReply(op, target, reason, hint string) string {
	s := "❌ denied: " + orDash(op) + " " + orDash(target) + " — " + reason
	if hint != "" {
		s += "\n" + hint
	}
	return s
}

func unknownReply(op, target string) string {
	return "⚠ unknown: " + orDash(op) + " " + orDash(target) + " — 結果不明、GitHub で確かめてから再依頼してください"
}

func resultReply(cmd command, res result, removed []int) string {
	switch {
	case res.state == stateDone:
		s := "✅ ok: " + cmd.op + " " + cmd.target() + " " + orDash(res.url)
		if len(removed) > 0 {
			s += fmt.Sprintf("\nfooter に似た行を %d 行除いて投稿しました (本文の %s 行目)", len(removed), lineList(removed))
		}
		return s
	case res.state == stateUnknown:
		return unknownReply(cmd.op, cmd.target())
	case res.reason != "":
		return deniedReply(cmd.op, cmd.target(), res.reason, "")
	default:
		return "❌ failed: " + cmd.op + " " + cmd.target() + " — " + res.summary
	}
}

// lineList は行番号を並べる。多いときは先頭だけにする。
func lineList(lines []int) string {
	const max = 20
	var s []string
	for _, n := range lines[:min(len(lines), max)] {
		s = append(s, strconv.Itoa(n))
	}
	if len(lines) > max {
		s = append(s, "ほか")
	}
	return strings.Join(s, "、")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
