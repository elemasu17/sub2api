package service

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestForwardedWeeklyBoundToRealRequestAndWindow(t *testing.T) {
	a := &Account{ID: 221, Platform: "openai", Type: "oauth", Credentials: map[string]any{"access_token": "fixture", "refresh_token": "refresh", "chatgpt_account_id": "workspace"}}
	req := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	req.Header.Set("ChatGPT-Account-Id", "workspace")
	resp := &http.Response{StatusCode: 200, Request: req, Header: http.Header{}}
	now := time.Now().UTC().Truncate(time.Second)
	forwardedWeekly.Delete(forwardedGeneration(a))
	resp.Header.Set("x-codex-secondary-window-minutes", "10080")
	resp.Header.Set("x-codex-secondary-used-percent", "0")
	saveForwardedWeekly(a, req, resp, now)
	require.Equal(t, 0.0, LastForwardedWeekly(a, now).UsedPercent)
	resp.Header.Set("x-codex-secondary-window-minutes", "300")
	resp.Header.Set("x-codex-secondary-used-percent", "12")
	saveForwardedWeekly(a, req, resp, now.Add(time.Minute))
	require.Equal(t, now, LastForwardedWeekly(a, now.Add(time.Minute)).ObservedAt)
	resp.Header.Set("x-codex-secondary-window-minutes", "10080")
	resp.Header.Set("x-codex-secondary-used-percent", "100")
	saveForwardedWeekly(a, req, resp, now.Add(2*time.Minute))
	require.Equal(t, 100.0, LastForwardedWeekly(a, now.Add(2*time.Minute)).UsedPercent)
	require.Nil(t, LastForwardedWeekly(a, now.Add(17*time.Minute)))
	a.Credentials["access_token"] = "rotated"
	saveForwardedWeekly(a, req, resp, now.Add(3*time.Minute))
	require.Nil(t, LastForwardedWeekly(a, now.Add(3*time.Minute)))
}

func TestForwardedWeeklyKeepsNewestObservationForGeneration(t *testing.T) {
	a := &Account{ID: 222, Platform: "openai", Type: "oauth", Credentials: map[string]any{"access_token": "fixture", "refresh_token": "refresh", "chatgpt_account_id": "workspace"}}
	req := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	req.Header.Set("ChatGPT-Account-Id", "workspace")
	resp := &http.Response{StatusCode: 200, Request: req, Header: http.Header{}}
	now := time.Now().UTC().Truncate(time.Second)
	forwardedWeekly.Delete(forwardedGeneration(a))

	resp.Header.Set("x-codex-secondary-window-minutes", "10080")
	resp.Header.Set("x-codex-secondary-used-percent", "0")
	saveForwardedWeekly(a, req, resp, now)
	resp.Header.Set("x-codex-secondary-used-percent", "35")
	saveForwardedWeekly(a, req, resp, now.Add(time.Minute))
	resp.Header.Set("x-codex-secondary-used-percent", "100")
	saveForwardedWeekly(a, req, resp, now.Add(-time.Second))

	sample := LastForwardedWeekly(a, now.Add(time.Minute))
	require.NotNil(t, sample)
	require.Equal(t, 35.0, sample.UsedPercent)
	require.Equal(t, now.Add(time.Minute), sample.ObservedAt)

	saveForwardedWeekly(a, req, resp, now.Add(2*time.Minute))
	sample = LastForwardedWeekly(a, now.Add(2*time.Minute))
	require.NotNil(t, sample)
	require.Equal(t, 100.0, sample.UsedPercent)
	require.Equal(t, now.Add(2*time.Minute), sample.ObservedAt)
}
