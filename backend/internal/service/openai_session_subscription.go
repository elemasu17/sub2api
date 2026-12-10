package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
)

// KnownOpenAIPlan keeps the documented subscription identifiers distinct. In
// particular, the Team 5x identifier is not the individual Pro 100 plan.
func KnownOpenAIPlan(value string) string {
	plan := strings.ToLower(strings.TrimSpace(value))
	if plan == "chatgptpro" {
		plan = "pro"
	}
	switch plan {
	case "free", "go", "plus", "prolite", "pro", "promax", "team", "business", "enterprise", "edu", "self_serve_business_prolite":
		return plan
	default:
		return ""
	}
}

func validSessionHeader(value string, max int) bool {
	if len(value) == 0 || len(value) > max {
		return false
	}
	for _, c := range value {
		if c < 33 || c > 126 {
			return false
		}
	}
	return true
}

// QuerySessionUsage reads exactly the supplied access token and workspace before
// an account exists. It does not refresh tokens, read/write account state, fetch
// reset credits, or cache a result. Error details and upstream bodies never cross
// this boundary because either can contain the supplied credentials.
func (s *OpenAIQuotaService) QuerySessionUsage(ctx context.Context, accessToken, workspace string) (*OpenAIQuotaUsage, error) {
	if _, _, err := openAIOAuthPrincipal(ctx); err != nil {
		return nil, err
	}
	if !validSessionHeader(accessToken, 32768) || !validSessionHeader(workspace, 256) {
		return nil, infraerrors.BadRequest("OPENAI_SESSION_SUBSCRIPTION_INVALID", "Invalid session subscription request")
	}
	if s == nil || s.privacyClientFactory == nil {
		return nil, infraerrors.New(http.StatusServiceUnavailable, "OPENAI_SESSION_SUBSCRIPTION_UNAVAILABLE", "Subscription read unavailable")
	}
	client, err := s.privacyClientFactory("")
	if err != nil || client == nil {
		return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_CLIENT_ERROR", "Subscription client unavailable")
	}
	client.SetRedirectPolicy(req.NoRedirectPolicy())
	callCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	resp, err := client.R().SetContext(callCtx).SetRetryCount(0).
		SetHeaders(buildCodexCommonHeaders(accessToken, workspace, false)).DisableAutoReadResponse().Get(chatGPTUsageURL)
	if err != nil {
		return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_REQUEST_FAILED", "Subscription request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, infraerrors.New(mapUpstreamStatus(resp.StatusCode), "OPENAI_QUOTA_UPSTREAM_ERROR", "Subscription upstream rejected the request")
	}
	const limit = 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit {
		return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_RESPONSE_INVALID", "Invalid subscription response")
	}
	var payload OpenAIQuotaUsage
	if json.Unmarshal(body, &payload) != nil {
		return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_RESPONSE_INVALID", "Invalid subscription response")
	}
	payload.FetchedAt = time.Now().Unix()
	return &payload, nil
}
