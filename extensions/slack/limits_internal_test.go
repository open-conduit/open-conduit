package slack

import "testing"

func TestToMrkdwn(t *testing.T) {
	for in, want := range map[string]string{
		"Back soon.": "Back soon.",
		"**Limit** & [why](https://example.com/a?b=1&c=2), or <https://example.com>": "*Limit* &amp; <https://example.com/a?b=1&amp;c=2|why>, or <https://example.com>",
		"a < b and [not a link] (x)": "a &lt; b and [not a link] (x)",
		"2 ** 3":                     "2 ** 3",
	} {
		if got := toMrkdwn(in); got != want {
			t.Errorf("%q is %q, want %q", in, got, want)
		}
	}
}
