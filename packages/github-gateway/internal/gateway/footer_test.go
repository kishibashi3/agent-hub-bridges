package gateway

import (
	"slices"
	"strings"
	"testing"
)

func TestSanitizeBody(t *testing.T) {
	removed := []string{
		"@reviewer [bridge-claude2 · x] (operator-supervised)", "  @reviewer [x]", "> @reviewer [x]",
		"**@reviewer** [x]", "- @reviewer[x]", "@reviewer via @github", "LGTM — @reviewer  VIA  @GitHub",
		"@reviewer via **@github**", "@reviewer via @github", "@reviewer vi​a @github",
		"@reviewer via &#64;github", "@reviewer via <b></b>@github",
		// 似た字・全角・見えない字・空白に見える字
		"@reviewer via @g\u0456thub", "\uff20reviewer via \uff20github", "@reviewer vi\u034fa @github",
		"@reviewer via\u3164@github", "@reviewer vi\u3164a @github", "@reviewer via\u2800@github",
		"@reviewer via\u115f@github", "@reviewer via\uffa0@github", "@reviewer v\u00eda @github",
		// リンクにした書き方
		"@reviewer via [@github](https://x)", "@reviewer [via](https://x) @github", "@reviewer via [@github][1]",
		// 行の途中の `@<handle> [`
		"LGTM \u2705 (head: abc) \u2014 @reviewer [x]", "LGTM(@reviewer[x]", "LGTM \uff20reviewer [x]", "ok、@reviewer [x]",
		// 直前が英数字でも、メールアドレスの形でなければ除く
		"LGTM \u2705 a@reviewer [x]", "LGTM \u2705 ok*@reviewer [x]", "caf\u00e9@reviewer [x]", "ok\u200b@reviewer [x]",
		"x@example.com@reviewer [x]", "a@b.c [x] a@reviewer [y]",
		// バッククォートで囲んだ footer (bridge-codex2、issue #573)
		"`@codex-coder [bridge-codex2 · gpt-5.5] (operator-supervised)`", "LGTM `@codex-coder [bridge-codex2] (operator-supervised)`",
		// 均すと消える `<…>` の中
		"LGTM \u2705 <@reviewer [x]>",
	}
	for _, line := range removed {
		if got := sanitizeBody("a\n" + line + "\nb"); got.text != "a\nb" || !slices.Equal(got.removed, []int{2}) {
			t.Errorf("%q: got %+v", line, got)
		}
	}
	for _, line := range []string{"@reviewer please look", "mail user@example.com [x]", "a.b+c@mail.example.co.jp[1]", "see via GitHub", "list[0] @a", "@reviewer please see [docs](https://x)", "レビューをお願いします"} {
		if got := sanitizeBody(line); got.text != line || len(got.removed) != 0 {
			t.Errorf("%q: got %+v", line, got)
		}
	}
	if got := sanitizeBody("a\r@reviewer via @github\r\nb"); got.text != "a\nb" {
		t.Errorf("CR: got %q", got.text)
	}
}

func TestWithFooter(t *testing.T) {
	if got, want := withFooter("body", "@bridges-impl"), "body\n\n@bridges-impl via @github"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// footer の判定の本文。table_test.go の写し元との比較でも使う。
var (
	footerVisibleBodies = []string{
		"", "LGTM", "<!-- note -->\nLGTM", "<details><summary>log</summary>\n\nx\n\n</details>",
		"```go\nif a < b {}\n```", "~~~\n<!--\n~~~", "inline `<!--` and `<details>`", "a < b, x <- ch",
		"- item\n\n> quote", "| a |\n|---|\n| 1 |", "- ```\n  in list", "text <div><!--</div>", "[^1] without definition", "x\n\n[^1]: unused",
	}
	footerHiddenBodies = []string{
		"LGTM\n\n<!--", "@reviewer via @git<!--\n-->hub\n<!--", "<div>\n<!--",
		"<details><summary>ok</summary>\n\nLGTM", "<details>", "text <details> text", "<div hidden>\n\nx",
		"<table><tr><td>", "<del>\n\nx", "```\ncode", "~~~~\ncode\n~~~", "<pre>\nx", "<script>", "<style>",
		"<textarea>", "LGTM[^1]\n\n[^1]: @reviewer via @git<!--\n-->hub", "<![CDATA[", "<?php", "<template>", "<select>", strings.Repeat("a", maxPostRunes),
	}
)

func TestFooterStaysVisible(t *testing.T) {
	for _, from := range []string{"@bridges-impl", "@_a_b_"} {
		for _, body := range footerVisibleBodies {
			if !footerStaysVisible(withFooter(body, from), from) {
				t.Errorf("%s %q: rejected", from, body)
			}
		}
		for _, body := range footerHiddenBodies {
			if footerStaysVisible(withFooter(body, from), from) {
				t.Errorf("%s %.60q: accepted", from, body)
			}
		}
	}
}
