package handler

import "testing"

func TestGrokWebSearchFailoverLimit(t *testing.T) {
	if maxGrokWebSearchFailoverAccounts != 6 {
		t.Fatalf("expected six failover accounts, got %d", maxGrokWebSearchFailoverAccounts)
	}
	if maxGrokWebSearchAttempts != 7 {
		t.Fatalf("expected seven total upstream attempts, got %d", maxGrokWebSearchAttempts)
	}
}
