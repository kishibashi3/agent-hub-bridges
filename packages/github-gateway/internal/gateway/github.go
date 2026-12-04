package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultAPIBase = "https://api.github.com"
	// maxRepoPages は起動時の鍵の確認で見る repo 一覧の上限 (100 件 × 20)。
	maxRepoPages = 20
	maxErrDetail = 600
)

// GitHub は REST API の呼び出し。
type GitHub struct {
	base string
	hc   *http.Client
}

// NewGitHub は api.github.com (base が空のとき) への client を作る。
func NewGitHub(base string) *GitHub {
	if base == "" {
		base = defaultAPIBase
	}
	return &GitHub{
		base: strings.TrimRight(base, "/"),
		hc: &http.Client{
			Timeout: 30 * time.Second,
			// redirect は追わない。改名・移管した repo の旧名で依頼すると、
			// 表で判定したのと別の repo に書けてしまうため。
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (g *GitHub) do(ctx context.Context, key Key, method, path string, payload any) (*http.Response, []byte, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "agent-hub-bridges/github-gateway")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp, nil, err
	}
	return resp, data, nil
}

// CheckKey は起動時の鍵の確認 (設計書 §7.1 の C0): 鍵が設定のアカウントのもので、
// 対象 owner の repo が 1 つ以上読めること。アカウントを見るのは token ファイルの取り違えを見つけるため。
func (g *GitHub) CheckKey(ctx context.Context, owner string, key Key) error {
	var user struct {
		Login string `json:"login"`
	}
	if err := g.getJSON(ctx, key, "/user", &user); err != nil {
		return err
	}
	if !strings.EqualFold(user.Login, key.Account) {
		return fmt.Errorf("token belongs to %q, config says account %q", user.Login, key.Account)
	}
	for page := 1; page <= maxRepoPages; page++ {
		var repos []struct {
			Owner struct {
				Login string `json:"login"`
			} `json:"owner"`
		}
		if err := g.getJSON(ctx, key, fmt.Sprintf("/user/repos?per_page=100&page=%d", page), &repos); err != nil {
			return err
		}
		for _, r := range repos {
			if strings.EqualFold(r.Owner.Login, owner) {
				return nil
			}
		}
		if len(repos) < 100 {
			break
		}
	}
	return fmt.Errorf("no repository of owner %q is readable with this token", owner)
}

func (g *GitHub) getJSON(ctx context.Context, key Key, path string, out any) error {
	resp, data, err := g.do(ctx, key, http.MethodGet, path, nil)
	if err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d: %s", path, resp.StatusCode, clip(data))
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	return nil
}

// result は書き込み 1 回の結果。
type result struct {
	state      string // stateDone / stateFailed / stateUnknown
	httpStatus int
	requestID  string
	url        string
	reason     string // 送り主に返す断りの語 (§3.4)。該当しなければ空
	summary    string // 送り主に返す短い説明
	detail     string // GitHub の応答の原文。監査にだけ残す
}

// CommentIssue は issue / PR にコメントを 1 件作る。再試行はしない。
func (g *GitHub) CommentIssue(ctx context.Context, key Key, owner, repo string, number int, body string) result {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repo, number)
	resp, data, err := g.do(ctx, key, http.MethodPost, path, map[string]string{"body": body})
	if resp == nil {
		// 送れたかどうか分からない (timeout・切断など)
		return result{state: stateUnknown, detail: err.Error()}
	}
	r := result{
		httpStatus: resp.StatusCode,
		requestID:  resp.Header.Get("X-GitHub-Request-Id"),
	}
	if resp.StatusCode == http.StatusCreated {
		var out struct {
			HTMLURL string `json:"html_url"`
		}
		r.state = stateDone
		if err := json.Unmarshal(data, &out); err == nil {
			r.url = out.HTMLURL
		}
		return r
	}
	r.detail = clip(data)
	retryAfter := resp.Header.Get("Retry-After")
	exhausted := resp.Header.Get("X-RateLimit-Remaining") == "0"
	limited := resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden &&
			(retryAfter != "" || exhausted || bytes.Contains(bytes.ToLower(data), []byte("rate limit"))))
	switch {
	case limited:
		r.state = stateFailed
		when := "不明"
		if retryAfter != "" {
			when = retryAfter + " 秒後"
		} else if reset := resp.Header.Get("X-RateLimit-Reset"); exhausted && reset != "" {
			if sec, err := parseUnix(reset); err == nil {
				when = sec.UTC().Format(time.RFC3339)
			}
		}
		r.summary = "rate limited, retry after " + when
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		r.state, r.reason = stateFailed, reasonKeyUnavailable
	case resp.StatusCode >= 300 && resp.StatusCode < 500:
		r.state = stateFailed
		r.summary = fmt.Sprintf("GitHub が HTTP %d を返しました (対象の repo・番号を確かめてください)", resp.StatusCode)
	default:
		// 5xx や想定外の 2xx は、作られたかどうか分からない
		r.state = stateUnknown
	}
	return r
}

func parseUnix(s string) (time.Time, error) {
	var sec int64
	if _, err := fmt.Sscanf(s, "%d", &sec); err != nil {
		return time.Time{}, err
	}
	return time.Unix(sec, 0), nil
}

func clip(b []byte) string {
	if len(b) <= maxErrDetail {
		return string(b)
	}
	n := maxErrDetail
	for n > 0 && !utf8.RuneStart(b[n]) {
		n--
	}
	return string(b[:n]) + "..."
}
