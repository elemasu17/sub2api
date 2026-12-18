package service

import (
	"net/http"
	"time"
)

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

// doOpenAIUpstream 只在 OpenAI OAuth 能力绑定已启用时把真实请求交给插件。
// 插件返回标准 http.Response，响应解析、错误映射、SSE 和计费仍由现有核心链处理。
func (s *OpenAIGatewayService) doOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	capture := poolCapture(request.Context())
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			// Plugins may rewrite the body. Record the handoff as unverified
			// and invalidate coverage, never infer a native send from a plugin.
			if capture != nil {
				capture.startAttempt(request, account)
				capture.headers(response, err, account)
				if capture.current != nil {
					capture.current.Generation = ""
					capture.current.Sent = ""
				}
			}
			if err == nil {
				saveForwardedWeekly(account, request, response, time.Now())
			}
			return response, err
		}
	}
	// Compress the native request after plugins have had a chance to handle it.
	if err := applyCodexRequestCompression(request, account); err != nil {
		return nil, err
	}
	capture.startAttempt(request, account)
	response, err := s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
	capture.headers(response, err, account)
	if err == nil {
		saveForwardedWeekly(account, request, response, time.Now())
	}
	return response, err
}

// doOpenAIAccountTestUpstream 让 OpenAI OAuth 账号测试与真实转发使用同一插件路径。
// The boolean identifies responses issued by the native upstream transport.
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	useTLSFallback bool,
) (*http.Response, bool, error) {
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, false, err
		}
	}
	if useTLSFallback {
		response, err := s.httpUpstream.DoWithTLS(
			request,
			proxyURL,
			account.ID,
			account.Concurrency,
			s.tlsFPProfileService.ResolveTLSProfile(account),
		)
		return response, true, err
	}
	response, err := s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
	return response, true, err
}
