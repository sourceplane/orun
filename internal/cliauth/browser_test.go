package cliauth

import (
	"reflect"
	"testing"
)

// A sign-in URL carries several parameters. On Windows `cmd /c start <url>`
// ends at the first &, so the browser opened a URL without its state.
func TestBrowserCommandKeepsTheWholeURL(t *testing.T) {
	const url = "https://app.example.com/cli/login?redirect_uri=http%3A%2F%2F127.0.0.1%3A5000&state=s&code_challenge=c"
	for goos, want := range map[string][]string{
		"darwin":  {"open", url},
		"linux":   {"xdg-open", url},
		"windows": {"rundll32", "url.dll,FileProtocolHandler", url},
	} {
		if got := browserCommand(goos, url); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %q, want %q", goos, got, want)
		}
	}
}
