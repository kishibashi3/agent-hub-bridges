package gateway

import "testing"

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

func TestWithFooter(t *testing.T) {
	if got, want := withFooter("body", "@bridges-impl"), "body\n\n@bridges-impl via @github"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
