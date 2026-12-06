package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

type sent struct{ to, body, causedBy string }

type fakeHub struct {
	sent    []sent
	read    []string
	sendErr error
}

func (h *fakeHub) SendMessage(_ context.Context, to, body, causedBy string) error {
	if h.sendErr != nil {
		return h.sendErr
	}
	h.sent = append(h.sent, sent{to, body, causedBy})
	return nil
}

func (h *fakeHub) MarkAsRead(_ context.Context, id string) error {
	h.read = append(h.read, id)
	return nil
}

func (h *fakeHub) last(t *testing.T) sent {
	t.Helper()
	if len(h.sent) == 0 {
		t.Fatal("no reply sent")
	}
	return h.sent[len(h.sent)-1]
}

type env struct {
	t   *testing.T
	dir string
	gh  *fakeGitHub
	api *GitHub
	g   *Gateway
	hub *fakeHub
	now time.Time
	seq int
}

func newFiles(t *testing.T) *env {
	t.Helper()
	fake, api := newFakeGitHub(t)
	return &env{
		t: t, dir: writeFiles(t), gh: fake, api: api,
		hub: &fakeHub{}, now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC),
	}
}

func (e *env) config() *Config {
	e.t.Helper()
	cfg, err := LoadConfig(filepath.Join(e.dir, "config.yaml"))
	if err != nil {
		e.t.Fatal(err)
	}
	return cfg
}

func (e *env) start() error {
	g, err := New(context.Background(), e.config(), "@github", e.api)
	if err != nil {
		return err
	}
	g.now = func() time.Time { return e.now }
	e.g = g
	e.t.Cleanup(func() { _ = g.Close() })
	return nil
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := newFiles(t)
	if err := e.start(); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) msg(from, body string) agenthub.Message {
	e.seq++
	return agenthub.Message{
		ID: fmt.Sprintf("m%d", e.seq), Sender: from, To: "@github", Body: body,
		CausedBy: "cause", Timestamp: e.now.Format(time.RFC3339Nano),
	}
}

func (e *env) send(from, body string) agenthub.Message {
	e.t.Helper()
	m := e.msg(from, body)
	if err := e.g.Handle(context.Background(), e.hub, m); err != nil {
		e.t.Fatal(err)
	}
	return m
}

func (e *env) col(msgID, column string) string {
	e.t.Helper()
	var v string
	if err := e.g.audit.db.QueryRow(`SELECT "`+column+`" FROM audit WHERE msg_id=?`, msgID).Scan(&v); err != nil {
		e.t.Fatal(err)
	}
	return v
}

func TestRefusalTable(t *testing.T) {
	const c = "\nhello"
	tests := []struct {
		name, from, body, want string // want は返信の 1 行目
	}{
		{"① other owner", "@bridges-impl", "/issue comment org-b/app#1" + c,
			"❌ denied: issue.comment org-b/app#1 — owner-not-allowed"},
		{"② org-b peer to kishibashi3", "@b-planner", "/pr merge kishibashi3/agent-hub#3 sha=" + strings.Repeat("a", 40) + " method=squash",
			"❌ denied: pr.merge kishibashi3/agent-hub#3 — owner-not-allowed"},
		{"③ merge on narrowed repo", "@b-planner", "/pr merge org-b/app#3 sha=x",
			"❌ denied: pr.merge org-b/app#3 — op-not-in-repo"},
		{"③ narrowed repo, other case", "@b-planner", "/pr merge Org-B/APP#3",
			"❌ denied: pr.merge org-b/app#3 — op-not-in-repo"},
		{"③ close is not in impl", "@b-coder", "/issue close org-b/app#3",
			"❌ denied: issue.close org-b/app#3 — op-not-in-role"},
		{"merge is not in impl", "@bridges-impl", "/pr merge kishibashi3/agent-hub#3",
			"❌ denied: pr.merge kishibashi3/agent-hub#3 — op-not-in-role"},
		{"no such op: delete", "@planner", "/issue delete kishibashi3/agent-hub#3",
			"❌ denied: - - — bad-args"},
		{"no such op: variable", "@planner", "/variable set kishibashi3/agent-hub X=1",
			"❌ denied: - - — bad-args"},
		{"unknown peer", "@stranger", "/issue comment kishibashi3/agent-hub#3" + c,
			"❌ denied: issue.comment kishibashi3/agent-hub#3 — no-role"},
		{"unknown peer, bad shape", "@stranger", "/whatever",
			"❌ denied: - - — no-role"},
		{"scheduler has no role", "@scheduler", "/issue comment kishibashi3/agent-hub#3" + c,
			"❌ denied: issue.comment kishibashi3/agent-hub#3 — no-role"},
		{"policy repo", "@bridges-impl", "/issue comment Kishibashi3/Agent-Hub-Gateway-Policy#1" + c,
			"❌ denied: issue.comment kishibashi3/agent-hub-gateway-policy#1 — op-not-in-repo"},
		{"unregistered owner", "@bridges-impl", "/issue comment someone/repo#1" + c,
			"❌ denied: issue.comment someone/repo#1 — owner-not-allowed"},
		{"allowed but not implemented", "@bridges-impl", "/push kishibashi3/agent-hub main",
			"❌ denied: push kishibashi3/agent-hub — bad-args"},
		{"owner omitted", "@bridges-impl", "/issue comment agent-hub#1" + c, "❌ denied: issue.comment - — bad-args"},
		{"no number", "@bridges-impl", "/issue comment kishibashi3/agent-hub" + c,
			"❌ denied: issue.comment kishibashi3/agent-hub — bad-args"},
		{"extra argument", "@bridges-impl", "/issue comment kishibashi3/agent-hub#1 now" + c,
			"❌ denied: issue.comment kishibashi3/agent-hub#1 — bad-args"},
		{"double space", "@bridges-impl", "/issue  comment kishibashi3/agent-hub#1" + c, "❌ denied: - - — bad-args"},
		{"dot repo", "@bridges-impl", "/issue comment kishibashi3/..#1" + c, "❌ denied: issue.comment - — bad-args"},
		{"no body", "@bridges-impl", "/issue comment kishibashi3/agent-hub#1\n  \n",
			"❌ denied: issue.comment kishibashi3/agent-hub#1 — bad-args"},
		{"footer only body", "@bridges-impl", "/issue comment kishibashi3/agent-hub#1\n@reviewer [x] (y)",
			"❌ denied: issue.comment kishibashi3/agent-hub#1 — bad-args"},
		{"propose is stage 2", "@bridges-impl", "/propose", "❌ denied: - - — bad-args"},
		{"ping with args", "@bridges-impl", "/ping now", "❌ denied: - - — bad-args"},
		{"not a command", "@bridges-impl", "please comment", "❌ denied: - - — bad-args"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			m := e.send(tc.from, tc.body)
			got := e.hub.last(t)
			first, _, _ := strings.Cut(got.body, "\n")
			if first != tc.want || got.to != tc.from || got.causedBy != m.ID {
				t.Errorf("reply = %+v, want first line %q", got, tc.want)
			}
			if len(e.gh.posts) != 0 {
				t.Errorf("GitHub was written: %+v", e.gh.posts)
			}
			reason := tc.want[strings.LastIndex(tc.want, "— ")+len("— "):]
			if d, r, s := e.col(m.ID, "decision"), e.col(m.ID, "deny_reason"), e.col(m.ID, "state"); d != "denied" || r != reason || s != "done" {
				t.Errorf("audit = %s/%s/%s, want denied/%s/done", d, r, s, reason)
			}
			if len(e.hub.read) != 1 {
				t.Errorf("read = %v", e.hub.read)
			}
		})
	}
}

func TestPing(t *testing.T) {
	e := newEnv(t)
	for _, from := range []string{"@stranger", "@bridges-impl", "@scheduler"} {
		e.send(from, "/ping")
		if got := e.hub.last(t); got.body != "pong" || got.to != from {
			t.Errorf("reply = %+v", got)
		}
	}
}

func TestCommentSelectsKeyByOwnerAndReplacesFooter(t *testing.T) {
	for _, tc := range []struct{ from, repo, token, keyID string }{
		{"@bridges-impl", "kishibashi3/agent-hub", tokenK, "pat:kishibashi3"},
		{"@b-planner", "org-b/app", tokenB, "pat:org-b"},
		// 大文字で頼まれても、鍵は小文字の owner で引く
		{"@b-planner", "Org-B/APP", tokenB, "pat:org-b"},
	} {
		e := newEnv(t)
		repo := strings.ToLower(tc.repo)
		m := e.send(tc.from, "/issue comment "+tc.repo+"#7\nLGTM ✅\n\n@reviewer [bridge-claude2 · m] (operator-supervised)\n@reviewer via @github\n")
		want := post{"/repos/" + repo + "/issues/7/comments", tc.token, "LGTM ✅\n\n" + tc.from + " via @github"}
		if len(e.gh.posts) != 1 || e.gh.posts[0] != want {
			t.Fatalf("posts = %+v, want %+v", e.gh.posts, want)
		}
		if got := e.hub.last(t).body; !strings.HasPrefix(got, "✅ ok: issue.comment "+repo+"#7 https://github.example/c/1") || !strings.Contains(got, "2 行除いて投稿しました (本文の 3、4 行目)") {
			t.Errorf("reply = %q", got)
		}
		for col, want := range map[string]string{
			"decision": "allowed", "state": "done", "key_id": tc.keyID, "github_request_id": "REQ-1",
			"result_url": "https://github.example/c/1", "from": tc.from, "caused_by": "cause",
			"op": "issue.comment", "target": repo + "#7", "policy_sha": e.g.PolicySHA(), "http_status": "201",
		} {
			if got := e.col(m.ID, col); got != want {
				t.Errorf("%s = %q, want %q", col, got, want)
			}
		}
		for _, col := range []string{"received_at", "started_at", "finished_at", "replied_at", "role", "token_scope", "args_digest"} {
			if e.col(m.ID, col) == "" {
				t.Errorf("%s is empty", col)
			}
		}
		if strings.Contains(e.col(m.ID, "token_scope"), tc.token) {
			t.Error("token leaked into audit")
		}
	}
}

// 結果の分類そのものは TestCommentIssue。ここは返信の言葉と監査の state を見る。
func TestGitHubFailureReplies(t *testing.T) {
	status := func(code int, body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			fmt.Fprint(w, body)
		}
	}
	for _, tc := range []struct {
		name    string
		respond func(http.ResponseWriter, *http.Request)
		state   string
		reason  string
		reply   string
	}{
		{"401", status(401, `{"message":"Bad credentials"}`), "failed", "key-unavailable", "❌ denied: issue.comment kishibashi3/agent-hub#1 — key-unavailable"},
		{"403", status(403, `{"message":"Resource not accessible"}`), "failed", "key-unavailable", "❌ denied: issue.comment kishibashi3/agent-hub#1 — key-unavailable"},
		{"404", status(404, `{"message":"Not Found"}`), "failed", "", "❌ failed: issue.comment kishibashi3/agent-hub#1 — GitHub が HTTP 404"},
		{"502", status(502, "bad gateway"), "unknown", "", "⚠ unknown: issue.comment kishibashi3/agent-hub#1 — 結果不明"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.gh.respond = tc.respond
			m := e.send("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nx")
			if got := e.hub.last(t).body; !strings.HasPrefix(got, tc.reply) || strings.Contains(got, "Bad credentials") {
				t.Errorf("reply = %q, want %q", got, tc.reply)
			}
			for col, want := range map[string]string{"decision": "allowed", "state": tc.state, "deny_reason": tc.reason} {
				if got := e.col(m.ID, col); got != want {
					t.Errorf("%s = %q, want %q", col, got, want)
				}
			}
		})
	}
}

func TestDuplicateDeliveryAndReplyRetry(t *testing.T) {
	e := newEnv(t)
	e.hub.sendErr = errors.New("hub down")
	m := e.send("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nx")
	e.hub.sendErr = nil
	if err := e.g.Handle(context.Background(), e.hub, m); err != nil {
		t.Fatal(err)
	}
	e.g.FlushReplies(context.Background(), e.hub)
	if len(e.gh.posts) != 1 || len(e.hub.sent) != 1 {
		t.Errorf("posts = %d, replies = %d, want 1 and 1", len(e.gh.posts), len(e.hub.sent))
	}
}

func TestInterruptedRowBecomesUnknownAndIsNotRerun(t *testing.T) {
	e := newEnv(t)
	m := e.msg("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nx")
	if err := e.g.audit.insert(row{msgID: m.ID, from: m.Sender, receivedAt: stamp(e.now), op: opIssueComment, target: "kishibashi3/agent-hub#1"}); err != nil {
		t.Fatal(err)
	}
	if err := e.g.audit.start(m.ID, "impl", "sha", "pat:kishibashi3", "s", stamp(e.now)); err != nil {
		t.Fatal(err)
	}
	if err := e.g.Close(); err != nil {
		t.Fatal(err)
	}
	e.now = time.Now() // recover は起動時の時計で finished_at を書く
	if err := e.start(); err != nil {
		t.Fatal(err)
	}
	e.g.FlushReplies(context.Background(), e.hub)
	if err := e.g.Handle(context.Background(), e.hub, m); err != nil {
		t.Fatal(err)
	}
	if len(e.gh.posts) != 0 || e.col(m.ID, "state") != "unknown" {
		t.Errorf("posts = %d, state = %s", len(e.gh.posts), e.col(m.ID, "state"))
	}
	if len(e.hub.sent) != 1 || !strings.Contains(e.hub.sent[0].body, "結果不明") {
		t.Errorf("replies = %+v", e.hub.sent)
	}
}

func TestQueuedRowIsExecutedOnRedelivery(t *testing.T) {
	e := newEnv(t)
	m := e.msg("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nx")
	// process が判定の前に書く行と同じ列
	cmd := parseCommand(m.Body)
	digest := sha256.Sum256([]byte(cmd.body))
	if err := e.g.audit.insert(row{
		msgID: m.ID, causedBy: m.CausedBy, receivedAt: stamp(e.now), from: m.Sender,
		op: cmd.op, owner: cmd.owner, repo: cmd.repo, target: cmd.target(),
		argsHash: fmt.Sprintf("sha256:%s len=%d", hex.EncodeToString(digest[:]), len(cmd.body)),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.g.Handle(context.Background(), e.hub, m); err != nil {
		t.Fatal(err)
	}
	if len(e.gh.posts) != 1 || e.col(m.ID, "state") != stateDone || e.col(m.ID, "replied_at") == "" {
		t.Errorf("posts = %d, state = %s, replied_at = %q", len(e.gh.posts), e.col(m.ID, "state"), e.col(m.ID, "replied_at"))
	}
	if len(e.hub.sent) != 1 || !strings.HasPrefix(e.hub.sent[0].body, "✅ ok: ") || !slices.Equal(e.hub.read, []string{m.ID}) {
		t.Errorf("replies = %+v, read = %v", e.hub.sent, e.hub.read)
	}
}

func TestStartupExpiresStaleQueuedRows(t *testing.T) {
	e := newEnv(t)
	e.now = time.Now() // recover は起動時の時計で期限を測る
	rows := []struct {
		id, from, op string
		age          time.Duration
		state        string
		replied      bool
	}{
		{"fresh", "@bridges-impl", opIssueComment, time.Minute, stateQueued, false},
		{"stale", "@bridges-impl", opIssueComment, time.Hour, stateDone, true},
		{"ping", "@stranger", opPing, time.Hour, stateDone, true},
		{"too-old", "@bridges-impl", opIssueComment, 25 * time.Hour, stateDone, false},
		// replyGiveUp を過ぎた行は、送り主ごとの 1 通を使わない
		{"stray-too-old", "@bridges-impl", "", 25 * time.Hour, stateDone, false},
		{"stray-1", "@bridges-impl", "", 3 * time.Hour, stateDone, true},
		{"stray-2", "@bridges-impl", "", 2 * time.Hour, stateDone, false},
		{"stray-other", "@b-planner", "", 2 * time.Hour, stateDone, true},
	}
	for _, r := range rows {
		if err := e.g.audit.insert(row{msgID: r.id, from: r.from, op: r.op, receivedAt: stamp(e.now.Add(-r.age))}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.g.Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.start(); err != nil {
		t.Fatal(err)
	}
	e.g.FlushReplies(context.Background(), e.hub)

	var want, got []string
	for _, r := range rows {
		reason, decision := "", ""
		if r.state == stateDone {
			reason, decision = reasonExpired, decisionDenied
		}
		if s, d, c := e.col(r.id, "state"), e.col(r.id, "deny_reason"), e.col(r.id, "decision"); s != r.state || d != reason || c != decision {
			t.Errorf("%s: state = %q, deny_reason = %q, decision = %q", r.id, s, d, c)
		}
		if reply := e.col(r.id, "reply"); (reply != "") != r.replied {
			t.Errorf("%s: reply column = %q", r.id, reply)
		}
		if r.replied {
			want = append(want, r.id)
		}
	}
	for _, s := range e.hub.sent {
		got = append(got, s.causedBy)
		if !strings.HasPrefix(s.body, "❌ denied: ") || !strings.Contains(s.body, "— expired") {
			t.Errorf("%s: reply = %q", s.causedBy, s.body)
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("replied to %v, want %v", got, want)
	}

	// 起動時に閉じた依頼が後から再配送されても、返信は増えず、既読にするだけ
	n := len(e.hub.sent)
	for _, r := range rows {
		if r.state != stateDone {
			continue
		}
		m := e.msg(r.from, "redelivered")
		m.ID = r.id
		if err := e.g.Handle(context.Background(), e.hub, m); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(e.hub.read, r.id) {
			t.Errorf("%s: redelivery not marked as read", r.id)
		}
	}
	if len(e.hub.sent) != n {
		t.Errorf("reply on redelivery: %+v", e.hub.sent[n:])
	}

	// 起動時の返信の後は、同じ送り主の `/` で始まらない便に間隔を空けるまで返さない
	e.send("@bridges-impl", "hi")
	if len(e.hub.sent) != n {
		t.Errorf("stray reply after startup: %+v", e.hub.sent[n:])
	}
}

func TestAuditFailureDoesNotExecuteOrMarkRead(t *testing.T) {
	e := newEnv(t)
	if err := e.g.audit.db.Close(); err != nil {
		t.Fatal(err)
	}
	err := e.g.Handle(context.Background(), e.hub, e.msg("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nx"))
	if err == nil || len(e.gh.posts) != 0 || len(e.hub.read) != 0 {
		t.Errorf("err = %v, posts = %d, read = %v", err, len(e.gh.posts), e.hub.read)
	}
}

func TestExpired(t *testing.T) {
	e := newEnv(t)
	for _, ts := range []string{e.now.Add(-31 * time.Minute).Format(time.RFC3339), "", e.now.Add(time.Hour).Format(time.RFC3339)} {
		m := e.msg("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nx")
		m.Timestamp = ts
		if err := e.g.Handle(context.Background(), e.hub, m); err != nil {
			t.Fatal(err)
		}
		if got := e.col(m.ID, "deny_reason"); got != "expired" {
			t.Errorf("%q: deny_reason = %q", ts, got)
		}
	}
	if len(e.gh.posts) != 0 {
		t.Error("expired request was executed")
	}
}

func TestOnlyDirectMessages(t *testing.T) {
	e := newEnv(t)
	for _, m := range []agenthub.Message{
		{ID: "team", Sender: "@bridges-impl", To: "@team", Body: "/ping"},
		{ID: "self", Sender: "@github", To: "@github", Body: "/ping"},
	} {
		if err := e.g.Handle(context.Background(), e.hub, m); err != nil {
			t.Fatal(err)
		}
	}
	if len(e.hub.sent) != 0 || len(e.hub.read) != 2 {
		t.Errorf("sent = %+v, read = %v", e.hub.sent, e.hub.read)
	}
}

func TestStrayMessagesAreAnsweredOncePerInterval(t *testing.T) {
	e := newEnv(t)
	e.send("@bridges-impl", "thanks")
	e.send("@bridges-impl", "ok")
	if len(e.hub.sent) != 1 {
		t.Fatalf("replies = %d, want 1", len(e.hub.sent))
	}
	e.now = e.now.Add(strayReplyInterval)
	e.send("@bridges-impl", "again")
	if len(e.hub.sent) != 2 {
		t.Errorf("replies = %d, want 2", len(e.hub.sent))
	}
}

// 鍵の確認に通らなければ起動しない。Check は監査 DB を作らない。
func TestNewAndCheckVerifyKeys(t *testing.T) {
	e := newFiles(t)
	if err := Check(context.Background(), e.config(), e.api); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "audit.db")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Check touched the audit DB: %v", err)
	}
	write(t, filepath.Join(e.dir, "token-k"), tokenB+"\n", 0o600)
	for name, err := range map[string]error{
		"Check": Check(context.Background(), e.config(), e.api),
		"New":   e.start(),
	} {
		if err == nil || !strings.Contains(err.Error(), "belongs to") {
			t.Errorf("%s: err = %v, want %q", name, err, "belongs to")
		}
	}
}

func TestBodyThatHidesFooterIsDenied(t *testing.T) {
	e := newEnv(t)
	m := e.send("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nLGTM\n\n<!--")
	if got := e.hub.last(t).body; !strings.HasPrefix(got, "❌ denied: issue.comment kishibashi3/agent-hub#1 — bad-args\n") {
		t.Errorf("reply = %q", got)
	}
	if n := e.gh.postCount(); n != 0 {
		t.Errorf("posted %d times", n)
	}
	if d, s := e.col(m.ID, "decision"), e.col(m.ID, "state"); d != decisionDenied || s != stateDone {
		t.Errorf("decision = %s, state = %s", d, s)
	}
}

// 判定の最中に落ちた行は、次の起動で再判定せずに断り、監査に残す (#540)
func TestJudgingRowIsDeniedOnStartupAndNotRejudged(t *testing.T) {
	e := newEnv(t)
	e.now = time.Now() // recover は起動時の時計で finished_at を書く
	m := e.msg("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nx")
	if err := e.g.audit.insert(row{
		msgID: m.ID, from: m.Sender, receivedAt: stamp(e.now), op: opIssueComment, target: "kishibashi3/agent-hub#1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.g.audit.judging(m.ID); err != nil {
		t.Fatal(err)
	}
	old := e.msg("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nx")
	if err := e.g.audit.insert(row{
		msgID: old.ID, from: old.Sender, receivedAt: stamp(e.now.Add(-25 * time.Hour)), op: opIssueComment,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.g.audit.judging(old.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.g.Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.start(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{m.ID, old.ID} {
		if s, d, r := e.col(id, "state"), e.col(id, "decision"), e.col(id, "deny_reason"); s != stateDone || d != decisionDenied || r != reasonJudgeInterrupted {
			t.Errorf("%s: state = %s, decision = %s, deny_reason = %s", id, s, d, r)
		}
	}
	if e.col(old.ID, "reply") != "" || e.col(m.ID, "reply") == "" {
		t.Errorf("reply: old = %q, fresh = %q", e.col(old.ID, "reply"), e.col(m.ID, "reply"))
	}
	e.g.FlushReplies(context.Background(), e.hub)
	if len(e.hub.sent) != 1 || !strings.Contains(e.hub.sent[0].body, "— judge-interrupted") {
		t.Errorf("replies = %+v", e.hub.sent)
	}
	// 再配送されても実行せず、返信も増やさず、既読にする
	if err := e.g.Handle(context.Background(), e.hub, m); err != nil {
		t.Fatal(err)
	}
	if e.gh.postCount() != 0 || len(e.hub.sent) != 1 || !slices.Equal(e.hub.read, []string{m.ID}) {
		t.Errorf("posts = %d, replies = %d, read = %v", e.gh.postCount(), len(e.hub.sent), e.hub.read)
	}
}

// 判定を通った行は judging を経て running → done になり、断られた行も judging から閉じられる
func TestJudgingStateDoesNotBreakNormalPaths(t *testing.T) {
	e := newEnv(t)
	ok := e.send("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nLGTM")
	bad := e.send("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nLGTM\n\n<!--")
	if e.col(ok.ID, "state") != stateDone || e.col(ok.ID, "decision") != decisionAllowed || e.gh.postCount() != 1 {
		t.Errorf("ok: state = %s, posts = %d", e.col(ok.ID, "state"), e.gh.postCount())
	}
	if e.col(bad.ID, "state") != stateDone || e.col(bad.ID, "deny_reason") != reasonBadArgs {
		t.Errorf("bad: state = %s, reason = %s", e.col(bad.ID, "state"), e.col(bad.ID, "deny_reason"))
	}
}
