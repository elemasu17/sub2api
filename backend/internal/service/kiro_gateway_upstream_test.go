//go:build unit

package service

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/kiro"
	"github.com/stretchr/testify/require"
)

func TestKiroCallEndpointSendsFingerprintHeaders(t *testing.T) {
	var gotUA, gotOptout, gotAuth, gotTokenType string
	var gotBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotOptout = r.Header.Get("x-amzn-codewhisperer-optout")
		gotAuth = r.Header.Get("Authorization")
		gotTokenType = r.Header.Get("tokentype")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	svc := &KiroGatewayService{}
	account := &Account{ID: 1, Platform: PlatformKiro, Credentials: map[string]any{
		"auth_method":  "social",
		"access_token": "at_1",
		"machine_id":   "stable-machine",
	}}
	ep := kiro.Endpoint{URL: srv.URL, Origin: "AI_EDITOR", Name: "test"}

	resp, err := svc.callEndpoint(context.Background(), account, ep, []byte(`{"a":1}`))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, gotUA, "stable-machine")
	require.Equal(t, "true", gotOptout)
	require.Equal(t, "Bearer at_1", gotAuth)
	require.Empty(t, gotTokenType)
	require.JSONEq(t, `{"a":1}`, string(gotBody))
}

func TestKiroCallEndpointAPIKeyAccountSendsTokenType(t *testing.T) {
	var gotTokenType, gotAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTokenType = r.Header.Get("tokentype")
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	svc := &KiroGatewayService{}
	account := &Account{ID: 2, Platform: PlatformKiro, Credentials: map[string]any{
		"auth_method": "api_key",
		"api_key":     "kiro_ak_9",
	}}
	ep := kiro.Endpoint{URL: srv.URL, Origin: "AI_EDITOR", Name: "api-key-test"}

	resp, err := svc.callEndpoint(context.Background(), account, ep, []byte(`{}`))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, "API_KEY", gotTokenType)
	require.Equal(t, "Bearer kiro_ak_9", gotAuth)
}

func TestKiroCallEndpointUsesConfiguredProxy(t *testing.T) {
	var directCalls, proxyCalls int

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directCalls++
		w.WriteHeader(http.StatusTeapot)
	}))
	defer upstream.Close()

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls++
		if !r.URL.IsAbs() {
			t.Errorf("HTTP proxy must receive an absolute request URL, got %q", r.URL.String())
		}
		if r.URL.Scheme+"://"+r.URL.Host != upstream.URL {
			t.Errorf("proxy target = %q, want %q", r.URL.String(), upstream.URL)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()

	parsed, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(parsed.Host)
	require.NoError(t, err)
	proxyPort, err := strconv.Atoi(port)
	require.NoError(t, err)

	proxyID := int64(101)
	svc := &KiroGatewayService{}
	account := &Account{
		ID:       1,
		Platform: PlatformKiro,
		ProxyID:  &proxyID,
		Proxy:    &Proxy{ID: proxyID, Protocol: "http", Host: host, Port: proxyPort},
		Credentials: map[string]any{
			"auth_method":  "social",
			"access_token": "at_1",
		},
	}

	resp, err := svc.callEndpoint(context.Background(), account, kiro.Endpoint{URL: upstream.URL, Origin: "AI_EDITOR", Name: "proxy-test"}, []byte(`{}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, 1, proxyCalls)
	require.Equal(t, 0, directCalls)
}

func TestKiroCallEndpointNeverFallsBackToDirectWhenProxyFails(t *testing.T) {
	var directCalls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	proxyAddr := listener.Addr().String()
	require.NoError(t, listener.Close())
	proxyHost, proxyPortString, err := net.SplitHostPort(proxyAddr)
	require.NoError(t, err)
	proxyPort, err := strconv.Atoi(proxyPortString)
	require.NoError(t, err)

	proxyID := int64(102)
	svc := &KiroGatewayService{}
	account := &Account{
		ID:       1,
		Platform: PlatformKiro,
		ProxyID:  &proxyID,
		Proxy:    &Proxy{ID: proxyID, Protocol: "http", Host: proxyHost, Port: proxyPort},
		Credentials: map[string]any{
			"auth_method":  "social",
			"access_token": "at_1",
		},
	}

	_, err = svc.callEndpoint(context.Background(), account, kiro.Endpoint{
		URL: upstream.URL, Origin: "AI_EDITOR", Name: "proxy-fail-closed-test",
	}, []byte(`{}`))
	require.Error(t, err)
	require.Equal(t, 0, directCalls, "代理失败时绝不能回退到直连上游")
}

// TestKiroCallEndpointGeneratesAndPersistsMachineID 覆盖首次调用时的指纹固化。
func TestKiroCallEndpointGeneratesAndPersistsMachineID(t *testing.T) {
	var seenUA []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA = append(seenUA, r.Header.Get("User-Agent"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	svc := &KiroGatewayService{}
	account := &Account{ID: 3, Platform: PlatformKiro, Credentials: map[string]any{
		"auth_method":  "social",
		"access_token": "at",
	}}
	ep := kiro.Endpoint{URL: srv.URL, Origin: "AI_EDITOR", Name: "test"}

	for i := 0; i < 2; i++ {
		resp, err := svc.callEndpoint(context.Background(), account, ep, []byte(`{}`))
		require.NoError(t, err)
		_ = resp.Body.Close()
	}

	require.Len(t, seenUA, 2)
	require.Equal(t, seenUA[0], seenUA[1], "同一账号两次请求的指纹必须一致")
	require.NotEmpty(t, account.Credentials["machine_id"], "生成的指纹必须写回 credentials 供调用方落库")
}
