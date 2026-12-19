package service

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

type codexHTTP401Key struct{}

func (s *OpenAIGatewayService) handleOpenAIHTTPAccountError(ctx context.Context, a *Account, resp *http.Response, body []byte, model ...string) bool {
	return s.handleOpenAIAccountUpstreamError(withCodexHTTP401(ctx, a, resp), a, resp.StatusCode, resp.Header, body, model...)
}

// Only a real upstream response for the selected OAuth request can carry
// provenance. In particular, synthesized stream statuses and admin errors cannot.
func withCodexHTTP401(ctx context.Context, a *Account, resp *http.Response) context.Context {
	if ctx != nil && resp != nil && resp.StatusCode == http.StatusUnauthorized && poolAccount(a) &&
		a.GetChatGPTUserID() != "" && officialCodexRequest(resp.Request, a) &&
		resp.Request.Response == nil && (resp.Request.Host == "" || resp.Request.Host == resp.Request.URL.Host) &&
		len(resp.Request.Header.Values("Authorization")) == 1 && len(resp.Request.Header.Values("ChatGPT-Account-Id")) == 1 {
		if generation := CodexPoolGeneration(a); generation != "" {
			return context.WithValue(ctx, codexHTTP401Key{}, generation)
		}
	}
	return ctx
}

// Called only where the original 401 policy already requires permanent closure.
func (s *RateLimitService) handleUnauthorized(ctx context.Context, a *Account, msg string) {
	repo, ok := s.accountRepo.(interface {
		SetCodexUnauthorized(context.Context, *Account) error
	})
	if ok && ctx != nil && ctx.Value(codexHTTP401Key{}) == CodexPoolGeneration(a) {
		s.notifyAccountSchedulingBlocked(a, time.Time{}, "auth_error")
		if err := repo.SetCodexUnauthorized(ctx, a); err == nil {
			return
		}
		slog.Warn("codex_401_provenance_unavailable", "account_id", a.ID)
		// Retain ordinary disable behavior if the provenance store failed.
		msg = "Upstream authentication failed"
	}
	s.handleAuthError(ctx, a, msg)
}
