package gateway

import (
	"regexp"
	"strconv"
	"strings"
)

// command は DM 1 通を解釈した結果。
type command struct {
	op     string // 分からなければ空
	owner  string // 小文字
	repo   string // 小文字
	number int    // 番号の無い対象は 0
	body   string // 2 行目以降 (受け取ったまま)
	// malformed は決まった形でないことを表す。値は送り主に返す直し方。
	malformed string
}

// implementedOps は実行できる op。他の op は判定までして bad-args で断る。
var implementedOps = map[string]bool{opIssueComment: true}

var commandOps = map[string]string{
	"/issue create": opIssueCreate, "/issue comment": opIssueComment, "/issue close": opIssueClose,
	"/issue reopen": opIssueReopen, "/issue label": opIssueLabel,
	"/pr create": opPRCreate, "/pr comment": opPRComment, "/pr review": opPRReview, "/pr merge": opPRMerge,
}

var targetRe = regexp.MustCompile(`^([^/#\s]+/[^/#\s]+?)(?:#([1-9][0-9]{0,8}))?$`)

const usage = "使えるコマンド: /ping、/issue comment <owner>/<repo>#<n> (2 行目以降が本文)"

func isPing(msg string) bool { return strings.TrimRight(msg, " \r\n") == "/ping" }

// parseCommand は 1 行目の `/` コマンドを読む。推測で解釈しない。
//
// 実装していない op も op と対象までは読む。表の断り (owner-not-allowed など) を
// 実装前の op でも確かめられるようにするため (設計書 §3.2.1 の表)。
func parseCommand(msg string) command {
	first, body, _ := strings.Cut(msg, "\n")
	first = strings.TrimRight(first, " \r")
	c := command{body: body, malformed: usage}
	tok := strings.Split(first, " ")

	var rest []string
	switch {
	case tok[0] == "/push" && len(tok) >= 2:
		c.op, rest = opPush, tok[1:]
	case len(tok) >= 3:
		op, ok := commandOps[tok[0]+" "+tok[1]]
		if !ok {
			return c
		}
		c.op, rest = op, tok[2:]
	default:
		return c
	}

	m := targetRe.FindStringSubmatch(rest[0])
	if m == nil {
		return c
	}
	owner, repo, ok := splitRepo(m[1])
	if !ok {
		return c
	}
	c.owner, c.repo = owner, repo
	if m[2] != "" {
		c.number, _ = strconv.Atoi(m[2])
	}
	if !implementedOps[c.op] {
		c.malformed = ""
		return c
	}
	switch {
	case len(rest) != 1:
		c.malformed = "1 行目は `/issue comment <owner>/<repo>#<n>` だけにしてください"
	case c.number == 0:
		c.malformed = "対象は <owner>/<repo>#<n> の形で番号まで指定してください"
	case sanitizeBody(body).text == "":
		c.malformed = "本文がありません (2 行目以降に書く。footer に似た行は除かれます)"
	default:
		c.malformed = ""
	}
	return c
}

// target は返信と監査に書く対象の表記。
func (c command) target() string {
	if c.owner == "" {
		return ""
	}
	s := c.owner + "/" + c.repo
	if c.number != 0 {
		s += "#" + strconv.Itoa(c.number)
	}
	return s
}
