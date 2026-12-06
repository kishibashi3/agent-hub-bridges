package gateway

import (
	"bytes"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/extension/ast"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
)

// upstreamMarkdown は表を写し元 (extension.GFM) のままにした parser。判定の比較の基準。
var upstreamMarkdown = goldmark.New(goldmark.WithExtensions(extension.GFM, extension.Footnote), goldmark.WithRendererOptions(gmhtml.WithUnsafe()))

// tableBodies は表の形を変えた本文。
var tableBodies = []string{
	// セルが足りない・多い・無い
	"|a|b|c|\n|-|-|-|\n|1|", "|a|b|c|\n|-|-|-|\n|\n|\n|", "|a|b|\n|-|-|\n|1|2|3|4|", "|a|b|\n|-|-|\nplain", "a|b\n-|-\n1",
	"|a|\n|-|-|\n|1|2|", "|a|b|c|\n|-|-|\n|1|", "|\n|-|-|\n|1|", "||\n|-|\n||", "|a|b|\n|:-|-:|\n|1|\n|1|2|\n||", "|a|b|\n|:-:|-|\n|",
	// 表の前後・入れ子
	"text\n|a|b|\n|-|-|\n|1|\n\nafter", "> |a|b|\n> |-|-|\n> |1|", "- |a|b|\n  |-|-|\n  |1|", "|a|b|\n|-|-|\n|1|\n# h", "|a|\n|-|\n|1|\n|-|\n|2|",
	// `\|` と code span
	"|a|b|\n|-|-|\n|x\\|y|", "|a|b|\n|-|-|\n|`x\\|y`|", "|a|b|\n|-|-|\n|`x\\|y\\|<!--`|\n|`\\|`|z|", "|`a\\|b`|c|\n|-|-|\n|1|", "|a|b|\n|-|-|\n|`<!--`|", "|a|b|\n|-|-|\n|`x|<!--`|", "|a|b|\n|-|-|\n|1\\|",
	// セルの中の HTML
	"|a|b|\n|-|-|\n|<b>x</b>|", "|a|b|\n|-|-|\n|<details>|x|", "|a|b|\n|-|-|\n|<details>|\n|", "|<details>|b|\n|-|-|\n|1|",
	"|a|b|\n|-|-|\n|<!--|\n|", "|a|b|\n|-|-|\n|<!--|\n|\n\n-->", "|<!--|b|\n|-|-|\n|-->|", "|a|b|\n|-|-|\n|</table>|\n|\n|",
	"|a|b|\n|-|-|\n|</table><details>|\n|", "|a|b|\n|-|-|\n|<table>|\n|", "|a|b|\n|-|-|\n|<select>|\n|", "|a|b|\n|-|-|\n|</table><select>|\n|\n|",
	"|a|b|\n|-|-|\n|<textarea>|\n|", "|a|b|\n|-|-|\n|<script>|\n|", "|a|b|\n|-|-|\n|<style>|\n|\n\n</style>", "|a|b|\n|-|-|\n|<plaintext>|",
	"|a|b|\n|-|-|\n|<svg>|\n|", "|a|b|\n|-|-|\n|</table><svg>|\n|\n|", "|a|b|\n|-|-|\n|</table><math><mi>|\n|\n|", "|a|b|\n|-|-|\n|<template>|\n|",
	"|a|b|\n|-|-|\n|<a><b><i>|\n|", "|a|b|\n|-|-|\n|</td></tr></table></div>|\n|", "<div>\n\n|a|b|\n|-|-|\n|</div>|", "<table>\n\n|a|b|\n|-|-|\n|1|",
	// 脚注・打ち消し線・task list・linkify との組み合わせ
	"|a|b|\n|-|-|\n|x[^1]|\n\n[^1]: note", "x[^1]\n\n[^1]: |a|b|\n    |-|-|\n    |<!--|", "|a|b|\n|-|-|\n|~~x~~|www.example.com|\n\n- [ ] t",
	// 表の後の閉じていない HTML とコードブロック
	"|a|b|\n|-|-|\n|1|\n\n<details>", "|a|b|\n|-|-|\n|1|\n\n<!--", "|a|b|\n|-|-|\n|1|\n\n```", "<details>\n\n|a|b|\n|-|-|\n|1|\n\n</details>", "<!--\n|a|b|\n|-|-|\n|1|",
	// 表が途中で閉じ、空のセルの改行の数が最後の段落の文字に出る
	"|a|b|c|\n|-|-|-|\n|</table><p>x|\n|\n|",
	"|a|b|c|\n|-|-|-|\n|<p></table><textarea>|\n|\n|", "<div title=\"\n\n|a|b|\n|-|-|\n|x|\n\n\">",
	"|a|b|c|\n|-|-|-|\n|</table>|<template>|\n|``</td><p><div>|\n",
}

// withoutEmptyCells は空のセルの tag の文字と改行を除く。
func withoutEmptyCells(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "<td></td>\n", ""), "\n", "")
}

// assertSameAsUpstream は写し元と、判定の結果と、空のセルを除いた HTML が一致することを見る。
// セルの中の `</table>`・`<textarea>`・`<template>` などがあると、後ろの空のセルは改行や tag の文字として
// 最後の段落の文字列に残る (`<template>` の中では改行の位置も変わる)。段落の文字列はそれを除いて比べる。
// footer と一致するかは除かずに比べる。
func assertSameAsUpstream(t *testing.T, body string) {
	t.Helper()
	posted := withFooter(body, "@bridges-impl")
	for _, src := range []string{body, posted} {
		wantText, wantOK := lastParagraphOf(upstreamMarkdown, src)
		gotText, gotOK := lastParagraphOf(markdown, src)
		footer := footerLine("@bridges-impl")
		if wantOK != gotOK || (wantText == footer) != (gotText == footer) ||
			withoutEmptyCells(wantText) != withoutEmptyCells(gotText) {
			t.Errorf("%q: lastParagraph = %q, %v; upstream %q, %v", src, gotText, gotOK, wantText, wantOK)
		}
		render := func(md goldmark.Markdown) string {
			var out bytes.Buffer
			if err := md.Convert([]byte(src), &out); err != nil {
				t.Fatalf("%q: %v", src, err)
			}
			return strings.ReplaceAll(out.String(), "<td></td>\n", "")
		}
		if got, want := render(markdown), render(upstreamMarkdown); got != want {
			t.Errorf("%q: html\n%s\nupstream\n%s", src, got, want)
		}
	}
}

func TestTableSameAsUpstream(t *testing.T) {
	for _, bodies := range [][]string{footerVisibleBodies, footerHiddenBodies, tableBodies} {
		for _, body := range bodies {
			// 65536 字を超える本文は描画の確認をしないが、parser の比較はできる
			assertSameAsUpstream(t, body)
		}
	}
}

// 表の部品を乱数で並べた本文でも写し元と一致する (seed は固定)。
func TestTableSameAsUpstreamRandom(t *testing.T) {
	pieces := []string{
		"|", "|", "|", "|", "\n", "\n", "\n", "|-|-|\n", "|-|-|-|\n", ":-|", "-|", "a", " ", "\\", "`", "> ", "- ", "    ", "\n\n",
		"<details>", "</details>", "<!--", "-->", "<table>", "</table>", "<tr>", "<td>", "</td>", "<select>", "<svg>", "<math>", "<b>", "</b>",
		"<div>", "</div>", "<textarea>", "<a href=x>", "<template>", "<caption>", "<colgroup>", "<form>", "```", "[^1]", "[^1]: ", "~~",
		"<p>", "</p>", "</ol>", "</li>", "@bridges-impl via @github", "@bridges-impl via @git<!--\n-->hub", "<div title=\"", "\">",
	}
	r := rand.New(rand.NewPCG(538, 1))
	for range 1500 {
		var b strings.Builder
		b.WriteString([]string{"", "|a|b|\n|-|-|\n", "|a|b|c|\n|:-|-:|-|\n|", "|a|\n|-|-|\n"}[r.IntN(4)])
		for range 1 + r.IntN(30) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		assertSameAsUpstream(t, b.String())
		if t.Failed() {
			return
		}
	}
}

// セルの数は 列 × 行 ではなく本文の長さで抑えられる。写し元はこの本文で 45 万セルになる。
func TestTableCellsBoundedByInput(t *testing.T) {
	const cols, rows = 300, 1500
	src := []byte("|" + strings.Repeat("a|", cols) + "\n|" + strings.Repeat("-|", cols) + "\n" + strings.Repeat("|\n", rows))
	cells := 0
	_ = gast.Walk(markdown.Parser().Parse(text.NewReader(src)), func(n gast.Node, entering bool) (gast.WalkStatus, error) {
		if entering && n.Kind() == ast.KindTableCell {
			cells++
		}
		return gast.WalkContinue, nil
	})
	if cells != cols {
		t.Errorf("cells = %d, want %d (header only)", cells, cols)
	}
}

func TestFooterStaysVisibleOneAtATime(t *testing.T) {
	footerSem <- struct{}{}
	done := make(chan bool)
	go func() { done <- footerStaysVisible(withFooter("LGTM", "@bridges-impl"), "@bridges-impl") }()
	select {
	case <-done:
		t.Error("ran while another check held the semaphore")
		<-footerSem
		return
	case <-time.After(100 * time.Millisecond):
	}
	<-footerSem
	select {
	case ok := <-done:
		if !ok {
			t.Error("rejected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not run after release")
	}
}
