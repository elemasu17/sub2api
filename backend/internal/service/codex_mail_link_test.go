package service

import (
	"html"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCodexDeviceMailOriginAndFragment(t *testing.T) {
	start, err := newCodexCodes()
	require.NoError(t, err)
	require.Regexp(t, codexUserCode, start.UserCode)
	require.Regexp(t, codexDeviceCode, start.DeviceCode)
	binding := strings.Repeat("c", 64)
	for _, origin := range []string{"http://example.test", "https://someone@example.test", "https://example.test/?go=x", "https://example.test/path", "https://example.test#x"} {
		_, err := NewCodexMailLink(origin, start.UserCode, binding)
		require.Error(t, err)
	}
	link, err := NewCodexMailLink("https://example.test", start.UserCode, binding)
	require.NoError(t, err)
	body := link.body("alias+test@example.test", "012345")
	_, href, _ := strings.Cut(body, `href="`)
	href, _, _ = strings.Cut(href, `"`)
	raw := html.UnescapeString(href)
	base, f, ok := strings.Cut(raw, "#")
	require.True(t, ok)
	require.Equal(t, "https://example.test/codex/verify", base)
	values, err := url.ParseQuery(f)
	require.NoError(t, err)
	require.Equal(t, "alias+test@example.test", values.Get("email"))
	require.Equal(t, "012345", values.Get("verify_code"))
	require.Equal(t, start.UserCode, values.Get("user_code"))
	require.Equal(t, binding, values.Get("binding"))
	require.NotContains(t, body, start.DeviceCode)
}
