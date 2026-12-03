package service

import "testing"

func TestCodexLocalRedirect(t *testing.T) {
	for _, uri := range []string{"http://127.0.0.1:1024/codex/callback", "http://127.0.0.1:65535/codex/callback"} {
		if !validLocalRedirect(uri) {
			t.Errorf("rejected %q", uri)
		}
	}
	for _, uri := range []string{"http://localhost:4567/codex/callback", "http://127.0.0.1:80/codex/callback",
		"http://127.0.0.1:65536/codex/callback", "http://127.0.0.1:04567/codex/callback",
		"http://127.0.0.1:4567/codex/callback?", "http://127.0.0.1:4567/codex/callback#",
		"http://127.0.0.1:4567/other", "http://user@127.0.0.1:4567/codex/callback", "https://external.invalid/codex/callback"} {
		if validLocalRedirect(uri) {
			t.Errorf("accepted %q", uri)
		}
	}
}
