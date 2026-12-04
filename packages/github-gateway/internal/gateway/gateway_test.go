package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

const (
	tokenK = "tok-kishibashi3"
	tokenN = "tok-ntv"
)

type post struct{ path, auth, body string }

type fakeGitHub struct {
	mu    sync.Mutex
	posts []post
	// respond が nil でなければコメント作成の応答を差し替える
	respond func(w http.ResponseWriter, r *http.Request)
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/user":
		login := map[string]string{tokenK: "kishibashi3", tokenN: "k-ishibashi-ntv"}[auth]
		fmt.Fprintf(w, `{"login":%q}`, login)
	case r.Method == http.MethodGet && r.URL.Path == "/user/repos":
		if auth == tokenN {
			fmt.Fprint(w, `[{"owner":{"login":"kishibashi3"}},{"owner":{"login":"ntv-contech"}}]`)
		} else {
			fmt.Fprint(w, `[{"owner":{"login":"kishibashi3"}}]`)
		}
	case r.Method == http.MethodPost:
		data, _ := io.ReadAll(r.Body)
		var in struct{ Body string }
		_ = json.Unmarshal(data, &in)
		f.mu.Lock()
		f.posts = append(f.posts, post{r.URL.Path, auth, in.Body})
		respond := f.respond
		f.mu.Unlock()
		if respond != nil {
			respond(w, r)
			return
		}
		w.Header().Set("X-GitHub-Request-Id", "REQ-1")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"html_url":"https://github.example/c/1"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeGitHub) postCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts)
}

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
	cfg string
	gh  *fakeGitHub
	api *GitHub
	g   *Gateway
	hub *fakeHub
	now time.Time
	seq int
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func examplePolicy(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../examples/policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const testConfig = `
policy: policy.yaml
policy_repo: kishibashi3/agent-hub-gateway-policy
audit_db: audit.db
keys:
  provider: pat
  pats:
    kishibashi3: { path: token-k, account: kishibashi3, kind: oauth }
    ntv-contech: { path: token-n, account: k-ishibashi-ntv, kind: oauth }
  owner_key: { kishibashi3: kishibashi3, ntv-contech: ntv-contech }
`

func newFiles(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "policy.yaml"), examplePolicy(t), 0o644)
	write(t, filepath.Join(dir, "token-k"), tokenK+"\n", 0o600)
	write(t, filepath.Join(dir, "token-n"), tokenN+"\n", 0o600)
	write(t, filepath.Join(dir, "config.yaml"), testConfig, 0o644)
	fake := &fakeGitHub{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return &env{
		t: t, dir: dir, cfg: filepath.Join(dir, "config.yaml"), gh: fake, api: NewGitHub(srv.URL),
		hub: &fakeHub{}, now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC),
	}
}

func (e *env) start() error {
	cfg, err := LoadConfig(e.cfg)
	if err != nil {
		return err
	}
	g, err := New(context.Background(), cfg, "@github", e.api)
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

func TestJudgeAndRefusalTable(t *testing.T) {
	const c = "\nhello"
	tests := []struct {
		name, from, body, want string // want は返信の 1 行目
	}{
		{"① other owner", "@bridges-impl", "/issue comment ntv-contech/frontend#1" + c,
			"❌ denied: issue.comment ntv-contech/frontend#1 — owner-not-allowed"},
		{"② ntv peer to kishibashi3", "@ntv-planner", "/pr merge kishibashi3/agent-hub#3 sha=" + strings.Repeat("a", 40) + " method=squash",
			"❌ denied: pr.merge kishibashi3/agent-hub#3 — owner-not-allowed"},
		{"③ merge on narrowed repo", "@ntv-planner", "/pr merge ntv-contech/frontend#3 sha=x",
			"❌ denied: pr.merge ntv-contech/frontend#3 — op-not-in-repo"},
		{"③ narrowed repo, other case", "@ntv-planner", "/pr merge NTV-Contech/FrontEnd#3",
			"❌ denied: pr.merge ntv-contech/frontend#3 — op-not-in-repo"},
		{"③ close is not in impl", "@ntv-frontend-coder", "/issue close ntv-contech/frontend#3",
			"❌ denied: issue.close ntv-contech/frontend#3 — op-not-in-role"},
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
		{"@ntv-planner", "ntv-contech/frontend", tokenN, "pat:ntv-contech"},
	} {
		e := newEnv(t)
		m := e.send(tc.from, "/issue comment "+tc.repo+"#7\nLGTM ✅\n\n@reviewer [bridge-claude2 · m] (operator-supervised)\n@reviewer via @github\n")
		want := post{"/repos/" + tc.repo + "/issues/7/comments", tc.token, "LGTM ✅\n\n" + tc.from + " via @github"}
		if len(e.gh.posts) != 1 || e.gh.posts[0] != want {
			t.Fatalf("posts = %+v, want %+v", e.gh.posts, want)
		}
		if got := e.hub.last(t).body; !strings.HasPrefix(got, "✅ ok: issue.comment "+tc.repo+"#7 https://github.example/c/1") || !strings.Contains(got, "2 行") {
			t.Errorf("reply = %q", got)
		}
		for col, want := range map[string]string{
			"decision": "allowed", "state": "done", "key_id": tc.keyID, "github_request_id": "REQ-1",
			"result_url": "https://github.example/c/1", "from": tc.from, "caused_by": "cause",
			"op": "issue.comment", "target": tc.repo + "#7", "policy_sha": e.g.PolicySHA(), "http_status": "201",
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

func TestSanitizeBody(t *testing.T) {
	removed := []string{
		"@reviewer [bridge-claude2 · x] (operator-supervised)", "  @reviewer [x]", "> @reviewer [x]",
		"**@reviewer** [x]", "- @reviewer[x]", "@reviewer via @github", "LGTM — @reviewer  VIA  @GitHub",
		"@reviewer via **@github**", "@reviewer via @github", "@reviewer vi​a @github",
		"@reviewer via &#64;github", "@reviewer via <b></b>@github",
	}
	for _, line := range removed {
		if got := sanitizeBody("a\n" + line + "\nb"); got.text != "a\nb" || got.removed != 1 {
			t.Errorf("%q: got %+v", line, got)
		}
	}
	for _, line := range []string{"@reviewer please look", "mail user@example.com [x]", "see via GitHub", "list[0] @a"} {
		if got := sanitizeBody(line); got.text != line || got.removed != 0 {
			t.Errorf("%q: got %+v", line, got)
		}
	}
	if got := sanitizeBody("a\r@reviewer via @github\r\nb"); got.text != "a\nb" {
		t.Errorf("CR: got %q", got.text)
	}
}

func TestGitHubFailures(t *testing.T) {
	status := func(code int, header map[string]string, body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			for k, v := range header {
				w.Header().Set(k, v)
			}
			w.WriteHeader(code)
			fmt.Fprint(w, body)
		}
	}
	for _, tc := range []struct {
		name    string
		respond func(http.ResponseWriter, *http.Request)
		state   string
		reply   string
	}{
		{"401", status(401, nil, `{"message":"Bad credentials"}`), "failed", "— key-unavailable"},
		{"403", status(403, nil, `{"message":"Resource not accessible"}`), "failed", "— key-unavailable"},
		{"rate limit", status(403, map[string]string{"Retry-After": "60"}, `{}`), "failed", "rate limited, retry after 60 秒後"},
		{"404", status(404, nil, `{"message":"Not Found"}`), "failed", "HTTP 404"},
		{"moved repo is not followed", status(307, map[string]string{"Location": "/repos/x/y/issues/1/comments"}, ""), "failed", "HTTP 307"},
		{"502", status(502, nil, "bad gateway"), "unknown", "結果不明"},
		{"connection dropped", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "unknown", "結果不明"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.gh.respond = tc.respond
			m := e.send("@bridges-impl", "/issue comment kishibashi3/agent-hub#1\nx")
			if got := e.hub.last(t).body; !strings.Contains(got, tc.reply) || strings.Contains(got, "Bad credentials") {
				t.Errorf("reply = %q, want %q", got, tc.reply)
			}
			if got := e.col(m.ID, "state"); got != tc.state {
				t.Errorf("state = %q, want %q", got, tc.state)
			}
			if n := e.gh.postCount(); n != 1 {
				t.Errorf("posts = %d, want 1 (no retry, no redirect)", n)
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
	if err := e.g.audit.insert(row{msgID: m.ID, from: m.Sender, receivedAt: stamp(e.now)}); err != nil {
		t.Fatal(err)
	}
	if err := e.g.Handle(context.Background(), e.hub, m); err != nil {
		t.Fatal(err)
	}
	if len(e.gh.posts) != 1 {
		t.Errorf("posts = %d", len(e.gh.posts))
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

func TestStartupValidation(t *testing.T) {
	edit := func(file, old, new string) func(*env) {
		return func(e *env) {
			path := filepath.Join(e.dir, file)
			data, err := os.ReadFile(path)
			if err != nil {
				e.t.Fatal(err)
			}
			if !strings.Contains(string(data), old) {
				e.t.Fatalf("%s does not contain %q", file, old)
			}
			write(e.t, path, strings.Replace(string(data), old, new, 1), 0o644)
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*env)
		want   string
	}{
		{"unknown op", edit("policy.yaml", "pr.review, pr.comment", "pr.delete, pr.comment"), "unknown op"},
		{"unknown op in repos", edit("policy.yaml", "{ ops: [issue.comment, pr.comment, pr.create", "{ ops: [variable.set, pr.comment, pr.create"), "unknown op"},
		{"unknown role", edit("policy.yaml", "role: review, owners: [kishibashi3]", "role: admin, owners: [kishibashi3]"), "unknown role"},
		{"unknown owner", edit("policy.yaml", "role: review, owners: [kishibashi3]", "role: review, owners: [other]"), "unknown owner"},
		{"misspelled field", edit("policy.yaml", "\nrepos:", "\nrepo:"), "field repo not found"},
		{"duplicate member", edit("policy.yaml", `"@planner":`, `"@reviewer":`), "already defined"},
		{"scheduler member", edit("policy.yaml", `"@planner":`, `"@scheduler":`), "must not have a role"},
		{"push without prefixes", edit("policy.yaml", `push: { branch_prefixes: ["feat/", "fix/", "docs/", "test/", "refactor/"] }`, ""), "branch_prefixes"},
		{"repos without ops", edit("policy.yaml", "ntv-contech/frontend: { ops: [issue.comment, pr.comment, pr.create, pr.review, push] }", "ntv-contech/frontend: {}"), "ops is required"},
		{"version", edit("policy.yaml", "version: 2", "version: 1"), "version"},
		{"second document", edit("policy.yaml", "version: 2", "version: 2\n---"), ""},
		{"owner without key", edit("config.yaml", ", ntv-contech: ntv-contech }", " }"), "has no key"},
		{"key for unknown owner", edit("config.yaml", "owner_key: {", "owner_key: { other: kishibashi3,"), "not in policy owners"},
		{"no policy_repo", edit("config.yaml", "policy_repo: kishibashi3/agent-hub-gateway-policy", ""), "required"},
		{"app provider", edit("config.yaml", "provider: pat", "provider: app"), "must be pat"},
		{"key file mode", func(e *env) { write(e.t, filepath.Join(e.dir, "token-k"), tokenK, 0o640) }, "mode must be 600"},
		{"empty key file", func(e *env) { write(e.t, filepath.Join(e.dir, "token-k"), "\n", 0o600) }, "exactly one token"},
		{"swapped tokens", func(e *env) { write(e.t, filepath.Join(e.dir, "token-k"), tokenN, 0o600) }, "belongs to"},
		{"owner not readable", edit("config.yaml", "path: token-n, account: k-ishibashi-ntv", "path: token-k, account: kishibashi3"), "no repository of owner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFiles(t)
			tc.mutate(e)
			err := e.start()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := LoadConfig("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicy(cfg.PolicyPath); err != nil {
		t.Fatal(err)
	}
}

func TestSecondProcessCannotOpenAudit(t *testing.T) {
	e := newEnv(t)
	if a, err := OpenAudit(filepath.Join(e.dir, "audit.db")); err == nil {
		a.Close()
		t.Fatal("second open succeeded")
	}
}
