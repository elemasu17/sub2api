package service

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

func oauthGeneration(a *Account) string {
	if a == nil || !a.IsOpenAIOAuth() || a.IsShadow() || a.IsOpenAIAgentIdentity() || a.IsOpenAIPersonalAccessToken() || a.GetChatGPTAccountID() == "" || a.GetOpenAIAccessToken() == "" {
		return ""
	}
	raw, _ := json.Marshal([]any{a.ID, a.GetChatGPTAccountID(), a.GetOpenAIRefreshToken(), a.GetOpenAIAccessToken()})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

var generationKey = func() [32]byte {
	var key [32]byte
	rand.Read(key[:])
	return key
}()

// CodexPoolGeneration is the existing process-local, opaque scoped OAuth
// witness. Never export the intermediate digest or treat it as a durable ID.
func CodexPoolGeneration(a *Account) string {
	generation := oauthGeneration(a)
	if generation == "" {
		return ""
	}
	mac := hmac.New(sha256.New, generationKey[:])
	mac.Write([]byte(generation))
	return hex.EncodeToString(mac.Sum(nil))
}
