package main

import (
	"net/url"
	"testing"
)

// The url box: a URL starting with http:// or https:// goes there, the
// rest is a search
func TestNavURL(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"http://example.com/path", "http://example.com/path"},
		{"https://example.com/path", "https://example.com/path"},
		{"HTTP://example.com/path", "HTTP://example.com/path"},
		{"Https://example.com/path", "Https://example.com/path"},
		{" https://example.com/path ", "https://example.com/path"},
		{"http status codes", *searchEng + url.QueryEscape("http status codes")},
		{"example.com", *searchEng + url.QueryEscape("example.com")},
		{"a", "a"},
		{"", ""},
	} {
		if got := navURL(c.in); got != c.want {
			t.Errorf("navURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
