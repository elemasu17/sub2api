package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
)

// resolveKiroProxyURLStrict resolves an account proxy without ever turning a
// configured proxy into a direct connection.
//
// A nil ProxyID means that the account explicitly has no account-level proxy
// and direct access is allowed. Once ProxyID is present, every lookup and URL
// validation failure is returned to the caller. Kiro requests must fail before
// creating or using an HTTP client in that case.
func resolveKiroProxyURLStrict(ctx context.Context, account *Account, repo ProxyRepository) (string, error) {
	if account == nil || account.ProxyID == nil {
		return "", nil
	}

	proxyID := *account.ProxyID
	var proxy *Proxy
	if account.Proxy != nil {
		if account.Proxy.ID != proxyID {
			return "", fmt.Errorf("kiro: account %d proxy mismatch: proxy_id=%d loaded_proxy_id=%d", account.ID, proxyID, account.Proxy.ID)
		}
		proxy = account.Proxy
	} else {
		if repo == nil {
			return "", fmt.Errorf("kiro: account %d proxy %d is configured but proxy repository is unavailable", account.ID, proxyID)
		}
		loaded, err := repo.GetByID(ctx, proxyID)
		if err != nil {
			return "", fmt.Errorf("kiro: resolve account %d proxy %d: %w", account.ID, proxyID, err)
		}
		if loaded == nil {
			return "", fmt.Errorf("kiro: configured proxy %d for account %d was not found", proxyID, account.ID)
		}
		if loaded.ID != proxyID {
			return "", fmt.Errorf("kiro: proxy repository returned id %d for requested proxy %d", loaded.ID, proxyID)
		}
		account.Proxy = loaded
		proxy = loaded
	}

	rawURL := strings.TrimSpace(proxy.URL())
	normalized, _, err := proxyurl.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("kiro: invalid configured proxy %d: %w", proxyID, err)
	}
	if normalized == "" {
		return "", fmt.Errorf("kiro: configured proxy %d resolved to an empty URL", proxyID)
	}
	return normalized, nil
}
