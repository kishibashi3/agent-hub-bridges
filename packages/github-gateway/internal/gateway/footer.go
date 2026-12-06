package gateway

import (
	"bytes"
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/text/unicode/norm"
)

const (
	gatewayMark = "via @github"
	// maxPostRunes は GitHub のコメントの長さの上限。これより長い本文は描画の確認もしない。
	maxPostRunes = 65536
)

var (
	htmlTagRe    = regexp.MustCompile(`<[^<>]*>`)
	footerHeadRe = regexp.MustCompile(`^@[^\s\[\]]+ ?\[`)
	// 行の途中の `@<handle> [`
	mentionRe = regexp.MustCompile(`@([a-z0-9_.-]+) ?\[`)
	// メールアドレスの `@` の後ろの形 (`.` で区切った 2 つ以上の部分)
	domainRe = regexp.MustCompile(`^[a-z0-9_-]+(\.[a-z0-9_-]+)+$`)
	// markdown のリンク。画面にはリンクの文字だけが出る
	mdLinkRe = regexp.MustCompile(`\[([^\[\]]*)\](?:\([^()]*\)|\[[^\[\]]*\])?`)

	// extension.GFM の中身のうち、表だけはメモリを使わないもの (table.go) に替える (issue #538)。
	// 脚注は GFM の拡張に入っていない。GitHub は脚注を最後の段落の後ろに置くので、足しておく
	markdown = goldmark.New(
		goldmark.WithExtensions(extension.Linkify, sparseTable{}, extension.Strikethrough, extension.TaskList, extension.Footnote),
		goldmark.WithRendererOptions(gmhtml.WithUnsafe()),
	)

	// footerSem は footer の描画の確認を同時に 1 件にする。重い本文が重なってもメモリが件数倍にならない (issue #538)
	footerSem = make(chan struct{}, 1)
)

// confusables は footer の判定に使う字と見分けにくい字 (小文字化の後)。全部は挙げきれない。
var confusables = map[rune]rune{
	'а': 'a', 'α': 'a', 'ɑ': 'a',
	'ɡ': 'g', 'ց': 'g',
	'һ': 'h', 'հ': 'h',
	'і': 'i', 'ι': 'i', 'ı': 'i', 'ɪ': 'i',
	'т': 't', 'τ': 't',
	'υ': 'u', 'ս': 'u',
	'ν': 'v', 'ѵ': 'v',
	'ь': 'b', 'ƅ': 'b',
}

// isBlankLike は空白文字ではないが、画面では空白か何も無いように見える字
// (ハングルの filler と点字の空白。全角・半角の filler は NFKD で U+1160 などになる)。
func isBlankLike(r rune) bool { return r == '\u115f' || r == '\u1160' || r == '\u2800' }

type sanitized struct {
	text    string
	removed []int // 除いた行の番号 (本文の 1 行目が 1)
}

// sanitizeBody は本文から footer に似た行 (`@<handle> [` で始まる行、`via @github` を含む行) を除く
// (設計書 §3.1)。peer が書いた footer は信用しない。
func sanitizeBody(body string) sanitized {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.NewReplacer("\r", "\n", " ", "\n", " ", "\n").Replace(body)
	var out sanitized
	var kept []string
	for i, line := range strings.Split(body, "\n") {
		if looksLikeFooter(line) {
			out.removed = append(out.removed, i+1)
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

// looksLikeFooter は GitHub 上で footer と同じに見える書き方 (装飾・大文字・不可視文字・結合文字・
// 全角や似た字・文字参照・HTML タグ・リンク) を均してから判定する。
// 空白のように見える字は、空白として読む場合と、無いものとして読む場合の両方を見る。
// 均すと消える所 (`<…>` の中など) も画面に出ることがあるので、`@<handle> [` は生の行でも見る。
func looksLikeFooter(line string) bool {
	if hasMention(strings.ToLower(line)) {
		return true
	}
	s := norm.NFKD.String(html.UnescapeString(htmlTagRe.ReplaceAllString(line, "")))
	return matchesFooter(s, ' ') || matchesFooter(s, -1)
}

// matchesFooter は NFKD を通した 1 行を判定する。blank は isBlankLike の字の置き換え先 (-1 は捨てる)。
func matchesFooter(line string, blank rune) bool {
	s := strings.Map(func(r rune) rune {
		switch {
		case isBlankLike(r):
			return blank
		case unicode.In(r, unicode.Cf, unicode.Mn, unicode.Me), r == '*', r == '`', r == '~', r == '\\':
			return -1
		case unicode.IsSpace(r):
			return ' '
		}
		r = unicode.ToLower(r)
		if c, ok := confusables[r]; ok {
			return c
		}
		return r
	}, line)
	s = strings.Join(strings.Fields(s), " ")
	unlinked := mdLinkRe.ReplaceAllString(s, "$1")
	if strings.Contains(strings.ReplaceAll(unlinked, "_", ""), gatewayMark) {
		return true
	}
	// 行頭の引用・箇条書き・見出し・強調の記号は読み飛ばす
	return footerHeadRe.MatchString(strings.TrimLeft(s, " >-+_#|")) || hasMention(s)
}

// hasMention は小文字にした行に `@<handle> [` があるかを見る。メールアドレス (`@` の直前が英数字で、
// 後ろが domain の形) は数えない。直前の英数字だけで除外すると `a@reviewer [` が残る。
func hasMention(s string) bool {
	for _, m := range mentionRe.FindAllStringSubmatchIndex(s, -1) {
		email := m[0] > 0 && isASCIIAlnum(s[m[0]-1]) && domainRe.MatchString(s[m[2]:m[3]])
		if !email {
			return true
		}
	}
	return false
}

func isASCIIAlnum(b byte) bool { return 'a' <= b && b <= 'z' || '0' <= b && b <= '9' }

// withFooter はゲートウェイの footer を末尾に付ける。
func withFooter(text, from string) string {
	return text + "\n\n" + footerLine(from)
}

func footerLine(from string) string { return from + " " + gatewayMark }

// footerStaysVisible は、投稿する全文を描画したときに footer が末尾の独立した段落として残るかを見る。
// 本文に閉じていない HTML (`<!--`、`<details>` など) やコードブロックがあると、footer はその中に入って
// 隠れたり、別のものに見えたりする。書き方を列挙せず、描画の結果で判定する。
// 描画は goldmark と HTML5 の parser で、GitHub そのものではない。
func footerStaysVisible(posted, from string) bool {
	if utf8.RuneCountInString(posted) > maxPostRunes {
		return false
	}
	footerSem <- struct{}{}
	defer func() { <-footerSem }()
	want, ok := lastParagraph(footerLine(from))
	if !ok {
		return false
	}
	got, ok := lastParagraph(posted)
	return ok && got == want
}

// lastParagraph は描画した結果の最後の要素が、どの要素にも入っていない <p> ならその文字列を返す。
func lastParagraph(src string) (string, bool) { return lastParagraphOf(markdown, src) }

// lastParagraphOf は描画に使う parser を指定する lastParagraph (test で写し元と比べる)。
func lastParagraphOf(md goldmark.Markdown, src string) (string, bool) {
	var out bytes.Buffer
	if err := md.Convert([]byte(src), &out); err != nil {
		return "", false
	}
	root := &xhtml.Node{Type: xhtml.ElementNode, Data: "body", DataAtom: atom.Body}
	nodes, err := xhtml.ParseFragment(&out, root)
	if err != nil {
		return "", false
	}
	for i := len(nodes) - 1; i >= 0; i-- {
		n := nodes[i]
		if n.Type == xhtml.TextNode && strings.TrimSpace(n.Data) == "" {
			continue
		}
		if n.Type != xhtml.ElementNode || n.DataAtom != atom.P {
			return "", false
		}
		var text strings.Builder
		for d := range n.Descendants() {
			if d.Type == xhtml.TextNode {
				text.WriteString(d.Data)
			}
		}
		return text.String(), true
	}
	return "", false
}
