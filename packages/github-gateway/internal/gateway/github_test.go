package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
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
		login := map[string]string{tokenK: "kishibashi3", tokenB: "account-b"}[auth]
		fmt.Fprintf(w, `{"login":%q}`, login)
	case r.Method == http.MethodGet && r.URL.Path == "/user/repos":
		if auth == tokenB {
			fmt.Fprint(w, `[{"owner":{"login":"kishibashi3"}},{"owner":{"login":"org-b"}}]`)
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

func newFakeGitHub(t *testing.T) (*fakeGitHub, *GitHub) {
	t.Helper()
	fake := &fakeGitHub{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return fake, NewGitHub(srv.URL)
}

func TestCheckKey(t *testing.T) {
	_, api := newFakeGitHub(t)
	for _, tc := range []struct{ name, owner, account, token, want string }{
		{"ok", "kishibashi3", "kishibashi3", tokenK, ""},
		{"ok, other case", "ORG-B", "Account-B", tokenB, ""},
		{"swapped tokens", "kishibashi3", "kishibashi3", tokenB, "belongs to"},
		{"owner not readable", "org-b", "kishibashi3", tokenK, "no repository of owner"},
	} {
		err := api.CheckKey(context.Background(), tc.owner, Key{ID: "k", Account: tc.account, token: tc.token})
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestCommentIssue(t *testing.T) {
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
		name                   string
		respond                func(http.ResponseWriter, *http.Request)
		state, reason, summary string
	}{
		{"201", nil, stateDone, "", ""},
		{"401", status(401, nil, `{"message":"Bad credentials"}`), stateFailed, reasonKeyUnavailable, ""},
		{"403", status(403, nil, `{"message":"Resource not accessible"}`), stateFailed, reasonKeyUnavailable, ""},
		{"rate limit", status(403, map[string]string{"Retry-After": "60"}, `{}`), stateFailed, "", "rate limited, retry after 60 秒後"},
		{"404", status(404, nil, `{"message":"Not Found"}`), stateFailed, "", "HTTP 404"},
		{"moved repo is not followed", status(307, map[string]string{"Location": "/repos/x/y/issues/1/comments"}, ""), stateFailed, "", "HTTP 307"},
		{"502", status(502, nil, "bad gateway"), stateUnknown, "", ""},
		{"connection dropped", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, stateUnknown, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, api := newFakeGitHub(t)
			fake.respond = tc.respond
			res := api.CommentIssue(context.Background(), Key{ID: "k", token: tokenK}, "kishibashi3", "agent-hub", 7, "hello")
			if res.state != tc.state || res.reason != tc.reason || !strings.Contains(res.summary, tc.summary) {
				t.Errorf("result = %+v", res)
			}
			if tc.state == stateDone && (res.url != "https://github.example/c/1" || res.requestID != "REQ-1") {
				t.Errorf("result = %+v", res)
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			want := post{"/repos/kishibashi3/agent-hub/issues/7/comments", tokenK, "hello"}
			if len(fake.posts) != 1 || fake.posts[0] != want {
				t.Errorf("posts = %+v, want one %+v (no retry, no redirect)", fake.posts, want)
			}
		})
	}
}

func TestCommentIssueRefusesBadNames(t *testing.T) {
	fake, api := newFakeGitHub(t)
	for _, tc := range []struct{ owner, repo string }{
		{"kishibashi3", "agent-hub?x=1"}, {"kishibashi3", "agent-hub/../../orgs/x"}, {"kishibashi3", ".."},
		{"kishibashi3", "agent-hub#1"}, {"kishibashi3", "a%2Fb"}, {"kishibashi3/agent-hub", "x"}, {"", "agent-hub"},
	} {
		res := api.CommentIssue(context.Background(), Key{token: tokenK}, tc.owner, tc.repo, 1, "b")
		if res.state != stateFailed || res.httpStatus != 0 {
			t.Errorf("%q/%q: %+v", tc.owner, tc.repo, res)
		}
	}
	if n := fake.postCount(); n != 0 {
		t.Errorf("sent %d requests", n)
	}
}
