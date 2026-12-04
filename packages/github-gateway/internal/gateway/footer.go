package gateway

import (
	"html"
	"regexp"
	"strings"
	"unicode"
)

const gatewayMark = "via @github"

var (
	htmlTagRe    = regexp.MustCompile(`<[^<>]*>`)
	footerHeadRe = regexp.MustCompile(`^@[^\s\[\]]+ ?\[`)
)

type sanitized struct {
	text    string
	removed int
}

// sanitizeBody は本文から footer に似た行 (`@<handle> [` で始まる行、`via @github` を含む行) を除く
// (設計書 §3.1)。peer が書いた footer は信用しない。
func sanitizeBody(body string) sanitized {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.NewReplacer("\r", "\n", " ", "\n", " ", "\n").Replace(body)
	var out sanitized
	var kept []string
	for _, line := range strings.Split(body, "\n") {
		if looksLikeFooter(line) {
			out.removed++
			continue
		}
		kept = append(kept, line)
	}
	out.text = strings.TrimRight(strings.Join(kept, "\n"), " \t\n")
	if strings.TrimSpace(out.text) == "" {
		out.text = ""
	}
	return out
}

// looksLikeFooter は GitHub 上で footer と同じに見える書き方 (装飾・大文字・不可視文字・
// 文字参照・HTML タグ) を均してから判定する。
func looksLikeFooter(line string) bool {
	s := html.UnescapeString(htmlTagRe.ReplaceAllString(line, ""))
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.Is(unicode.Cf, r), r == '*', r == '`', r == '~', r == '\\':
			return -1
		case unicode.IsSpace(r):
			return ' '
		}
		return unicode.ToLower(r)
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if strings.Contains(strings.ReplaceAll(s, "_", ""), gatewayMark) {
		return true
	}
	// 行頭の引用・箇条書き・見出し・強調の記号は読み飛ばす
	return footerHeadRe.MatchString(strings.TrimLeft(s, " >-+_#|"))
}

// withFooter はゲートウェイの footer を末尾に付ける。
func withFooter(text, from string) string {
	return text + "\n\n" + from + " " + gatewayMark
}
