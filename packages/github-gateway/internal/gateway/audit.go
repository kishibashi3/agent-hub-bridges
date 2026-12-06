package gateway

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

const (
	decisionAllowed = "allowed"
	decisionDenied  = "denied"

	// replyGiveUp を過ぎた依頼の返信は再送しない。
	replyGiveUp = 24 * time.Hour
)

// 列は設計書 §3.5。error_detail (GitHub の応答の原文) と reply / replied_at (返信の再送) を足している。
const schema = `
CREATE TABLE IF NOT EXISTS audit (
  msg_id            TEXT PRIMARY KEY,
  caused_by         TEXT NOT NULL DEFAULT '',
  received_at       TEXT NOT NULL,
  started_at        TEXT NOT NULL DEFAULT '',
  finished_at       TEXT NOT NULL DEFAULT '',
  "from"            TEXT NOT NULL,
  op                TEXT NOT NULL DEFAULT '',
  owner             TEXT NOT NULL DEFAULT '',
  repo              TEXT NOT NULL DEFAULT '',
  target            TEXT NOT NULL DEFAULT '',
  args_digest       TEXT NOT NULL DEFAULT '',
  decision          TEXT NOT NULL DEFAULT '',
  deny_reason       TEXT NOT NULL DEFAULT '',
  role              TEXT NOT NULL DEFAULT '',
  policy_sha        TEXT NOT NULL DEFAULT '',
  key_id            TEXT NOT NULL DEFAULT '',
  token_scope       TEXT NOT NULL DEFAULT '',
  state             TEXT NOT NULL,
  http_status       INTEGER NOT NULL DEFAULT 0,
  github_request_id TEXT NOT NULL DEFAULT '',
  result_url        TEXT NOT NULL DEFAULT '',
  error_detail      TEXT NOT NULL DEFAULT '',
  reply             TEXT NOT NULL DEFAULT '',
  replied_at        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS audit_pending_reply ON audit(replied_at) WHERE replied_at = '';
`

// Audit は監査の記録。1 依頼 1 行。
type Audit struct {
	db   *sql.DB
	lock *os.File
}

type row struct {
	msgID, causedBy, receivedAt, from   string
	op, owner, repo, target, argsHash   string
	decision, denyReason, role          string
	policySHA, keyID, tokenScope        string
	state, finishedAt, reply, repliedAt string
}

// OpenAudit は監査 DB を開く。同じ DB を 2 つのプロセスが使うと、
// 片方の実行中の行をもう片方が unknown にしてしまうので、lock を取る。
func OpenAudit(path string) (*Audit, error) {
	lock, err := openPrivate(path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("audit lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("audit lock %s.lock: another gateway is using this database: %w", path, err)
	}
	f, err := openPrivate(path)
	if err != nil {
		lock.Close()
		return nil, fmt.Errorf("audit: %w", err)
	}
	f.Close()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)")
	if err != nil {
		lock.Close()
		return nil, fmt.Errorf("audit: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		lock.Close()
		return nil, fmt.Errorf("audit schema: %w", err)
	}
	return &Audit{db: db, lock: lock}, nil
}

// openPrivate は監査のファイルを開く (無ければ mode 600 で作る)。symlink は辿らない。
// 既にあるファイルは、通常ファイルで、持ち主の他に権限が無いことを確かめる。
func openPrivate(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	switch {
	case err != nil:
	case !info.Mode().IsRegular():
		err = fmt.Errorf("%s is not a regular file", path)
	case info.Mode().Perm()&0o077 != 0:
		err = fmt.Errorf("%s: group and others must have no access, got mode %o", path, info.Mode().Perm())
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Close は DB と lock を閉じる。
func (a *Audit) Close() error { return errors.Join(a.db.Close(), a.lock.Close()) }

// insert は queued の行を足す。msg_id がもう有れば何もしない。
func (a *Audit) insert(r row) error {
	_, err := a.db.Exec(`INSERT INTO audit (msg_id, caused_by, received_at, "from", op, owner, repo, target, args_digest, state)
		VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT(msg_id) DO NOTHING`,
		r.msgID, r.causedBy, r.receivedAt, r.from, r.op, r.owner, r.repo, r.target, r.argsHash, stateQueued)
	return err
}

func (a *Audit) get(msgID string) (row, error) {
	r := row{msgID: msgID}
	err := a.db.QueryRow(`SELECT caused_by, received_at, "from", op, owner, repo, target, args_digest, decision,
		deny_reason, role, policy_sha, key_id, token_scope, state, finished_at, reply, replied_at
		FROM audit WHERE msg_id = ?`, msgID).Scan(
		&r.causedBy, &r.receivedAt, &r.from, &r.op, &r.owner, &r.repo, &r.target, &r.argsHash, &r.decision,
		&r.denyReason, &r.role, &r.policySHA, &r.keyID, &r.tokenScope, &r.state, &r.finishedAt, &r.reply, &r.repliedAt)
	return r, err
}

// deny は queued の行を断りで閉じる。
func (a *Audit) deny(msgID, reason, role, policySHA, reply, now string) error {
	return a.transition(msgID, fromQueuedJudging, `decision=?, deny_reason=?, role=?, policy_sha=?, reply=?, finished_at=?, state=?`,
		decisionDenied, reason, role, policySHA, reply, now, stateDone)
}

// judging は queued の行を judging にする。判定のうち、メモリを大きく使いうる部分
// (本文の整形と footer の表示の確認) に入る前に通る。この状態のまま落ちた行は、次の起動で断る。
func (a *Audit) judging(msgID string) error {
	return a.transition(msgID, fromQueued, `state=?`, stateJudging)
}

// start は queued の行を running にする。実行の前に必ず通る。
func (a *Audit) start(msgID, role, policySHA, keyID, scope, now string) error {
	return a.transition(msgID, fromQueuedJudging, `decision=?, role=?, policy_sha=?, key_id=?, token_scope=?, started_at=?, state=?`,
		decisionAllowed, role, policySHA, keyID, scope, now, stateRunning)
}

// finish は running の行を結果で閉じる。GitHub が鍵を拒んだときのように、断りの語がある結果は
// deny_reason にも残す。decision はゲートウェイの判定なので allowed のまま。
func (a *Audit) finish(msgID string, res result, reply, now string) error {
	// 終わりでない状態 (queued など) を書くと、同じ依頼をもう一度実行できてしまう
	switch res.state {
	case stateDone, stateFailed, stateUnknown:
	default:
		return fmt.Errorf("audit: %s: %q is not a final state", msgID, res.state)
	}
	return a.transition(msgID, fromRunning,
		`state=?, deny_reason=?, http_status=?, github_request_id=?, result_url=?, error_detail=?, reply=?, finished_at=?`,
		res.state, res.reason, res.httpStatus, res.requestID, res.url, res.detail, reply, now)
}

// allowWithoutWrite は GitHub に何も書かないコマンド (/ping) の行を閉じる。
func (a *Audit) allowWithoutWrite(msgID, role, policySHA, reply, now string) error {
	return a.transition(msgID, fromQueued, `decision=?, role=?, policy_sha=?, reply=?, finished_at=?, state=?`,
		decisionAllowed, role, policySHA, reply, now, stateDone)
}

// transition は state が from のどれかの行を書き換える。
func (a *Audit) transition(msgID string, from []string, set string, args ...any) error {
	marks := strings.TrimSuffix(strings.Repeat("?,", len(from)), ",")
	args = append(args, msgID)
	for _, f := range from {
		args = append(args, f)
	}
	res, err := a.db.Exec(`UPDATE audit SET `+set+` WHERE msg_id=? AND state IN (`+marks+`)`, args...)
	return oneRow(res, err, "audit: %s is not in state %s", msgID, strings.Join(from, "/"))
}

var (
	fromQueued        = []string{stateQueued}
	fromQueuedJudging = []string{stateQueued, stateJudging}
	fromRunning       = []string{stateRunning}
)

// oneRow は UPDATE が 1 行を書き換えたことを確かめる。違えば format の error を返す。
func oneRow(res sql.Result, err error, format string, args ...any) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf(format, args...)
	}
	return nil
}

// running は running のまま残っている行の msg_id。
func (a *Audit) running() ([]string, error) {
	return a.ids(`SELECT msg_id FROM audit WHERE state = ? ORDER BY received_at`, stateRunning)
}

// queuedBefore は t より前に受け取って queued のまま残っている行の msg_id。
func (a *Audit) queuedBefore(t time.Time) ([]string, error) {
	return a.ids(`SELECT msg_id FROM audit WHERE state = ? AND received_at < ? ORDER BY received_at`, stateQueued, stamp(t))
}

// judgingRows は judging のまま残っている行の msg_id。
func (a *Audit) judgingRows() ([]string, error) {
	return a.ids(`SELECT msg_id FROM audit WHERE state = ? ORDER BY received_at`, stateJudging)
}

// pendingReplies は返信をまだ送れていない行の msg_id。
func (a *Audit) pendingReplies(now time.Time) ([]string, error) {
	return a.ids(`SELECT msg_id FROM audit WHERE replied_at = '' AND reply <> '' AND finished_at >= ? ORDER BY finished_at`,
		stamp(now.Add(-replyGiveUp)))
}

func (a *Audit) ids(query string, args ...any) ([]string, error) {
	rows, err := a.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// replied は未送の返信がある行に、送った時刻を書く。
func (a *Audit) replied(msgID, now string) error {
	res, err := a.db.Exec(`UPDATE audit SET replied_at=? WHERE msg_id=? AND reply <> '' AND replied_at = ''`, now, msgID)
	return oneRow(res, err, "audit: %s has no unsent reply", msgID)
}

// stamp は監査の時刻表記 (RFC 3339 UTC、秒の小数は 3 桁固定で文字列順 = 時刻順)。
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
