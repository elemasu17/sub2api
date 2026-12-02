package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	cache "github.com/patrickmn/go-cache"
)

const forwardedWeeklyTTL = 15 * time.Minute

var forwardedWeekly = cache.New(forwardedWeeklyTTL, time.Minute)
var forwardedWeeklyMu sync.Mutex

type ForwardedWeeklySample struct {
	UsedPercent float64   `json:"weekly_used_percent"`
	ObservedAt  time.Time `json:"observed_at"`
	ResetAt     *int64    `json:"weekly_reset_at"`
}

func forwardedGeneration(account *Account) string {
	if account == nil || account.ID <= 0 || !account.IsOpenAIOAuth() || account.IsShadow() || account.IsOpenAIAgentIdentity() || account.IsOpenAIPersonalAccessToken() {
		return ""
	}
	workspace, token := account.GetChatGPTAccountID(), account.GetOpenAIAccessToken()
	if workspace == "" || token == "" {
		return ""
	}
	value, _ := json.Marshal([]any{account.ID, workspace, token, account.GetOpenAIRefreshToken()})
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func officialCodexRequest(req *http.Request, account *Account) bool {
	return req != nil && req.URL != nil && req.Method == http.MethodPost && req.URL.Scheme == "https" && req.URL.Host == "chatgpt.com" &&
		req.URL.Path == "/backend-api/codex/responses" && req.Header.Get("ChatGPT-Account-Id") == account.GetChatGPTAccountID() &&
		req.Header.Get("Authorization") == "Bearer "+account.GetOpenAIAccessToken()
}

func saveForwardedWeekly(account *Account, request *http.Request, response *http.Response, at time.Time) {
	if response == nil || response.StatusCode < 200 || response.StatusCode >= 300 || account == nil ||
		!officialCodexRequest(request, account) || !officialCodexRequest(response.Request, account) {
		return
	}
	generation := forwardedGeneration(account)
	if generation == "" {
		return
	}
	var sample *ForwardedWeeklySample
	for _, window := range []string{"primary", "secondary"} {
		prefix := "x-codex-" + window + "-"
		if response.Header.Get(prefix+"window-minutes") != "10080" {
			continue
		}
		if sample != nil || len(response.Header.Values(prefix+"window-minutes")) != 1 || len(response.Header.Values(prefix+"used-percent")) != 1 {
			return
		}
		used, err := strconv.ParseFloat(strings.TrimSpace(response.Header.Get(prefix+"used-percent")), 64)
		if err != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 || used > 100 {
			return
		}
		sample = &ForwardedWeeklySample{UsedPercent: used, ObservedAt: at.UTC()}
		if reset, err := strconv.ParseInt(response.Header.Get(prefix+"reset-after-seconds"), 10, 64); err == nil && reset >= 0 && reset <= 604800 {
			value := at.Unix() + reset
			sample.ResetAt = &value
		}
	}
	if sample != nil {
		forwardedWeeklyMu.Lock()
		defer forwardedWeeklyMu.Unlock()
		if previous, ok := forwardedWeekly.Get(generation); ok {
			if previousSample, valid := previous.(ForwardedWeeklySample); valid && !sample.ObservedAt.After(previousSample.ObservedAt) {
				return
			}
		}
		forwardedWeekly.Set(generation, *sample, forwardedWeeklyTTL)
	}
}

func LastForwardedWeekly(account *Account, now time.Time) *ForwardedWeeklySample {
	value, ok := forwardedWeekly.Get(forwardedGeneration(account))
	sample, valid := value.(ForwardedWeeklySample)
	if !ok || !valid || sample.ObservedAt.After(now) || now.Sub(sample.ObservedAt) >= forwardedWeeklyTTL {
		return nil
	}
	return &sample
}
