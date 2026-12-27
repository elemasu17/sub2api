package service

import "strings"

// CodexMaskedEmail shows the desktop helper which account a key belongs to
// without revealing the address: up to two leading characters, then ***.
// An address without a usable local part yields "".
func CodexMaskedEmail(email string) string {
	local, domain, ok := strings.Cut(strings.TrimSpace(email), "@")
	if !ok || local == "" || domain == "" || strings.ContainsAny(email, " \t\r\n<>\"'") {
		return ""
	}
	r := []rune(local)
	keep := 2
	if len(r) <= 3 {
		keep = 1
	}
	return string(r[:keep]) + "***@" + domain
}
