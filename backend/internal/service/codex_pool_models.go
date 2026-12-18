package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// Catalog v1. Resolve the provider-qualified last segment only. No fuzzy
// matching: unknown suffixes or invalid calendar snapshots are not evidence.
var poolFamilyPattern = regexp.MustCompile(`^gpt-([1-9][0-9]?(?:\.[0-9]{1,2})?)(?:-(astra|luna))?(?:-(20[0-9]{2}-[0-9]{2}-[0-9]{2}))?(?:-(?:none|minimal|low|medium|high|xhigh|max))?(?:-(?:openai-)?compact)?$`)

func CodexPoolModelFamily(model string) string {
	if len(model) > 256 {
		return ""
	}
	id := canonicalizeOpenAIModelAliasSpelling(model)
	m := poolFamilyPattern.FindStringSubmatch(id)
	if m == nil {
		return ""
	}
	if m[3] != "" {
		if _, err := time.Parse("2006-01-02", m[3]); err != nil {
			return ""
		}
	}
	if m[2] != "" {
		return m[2]
	}
	// Only gpt-6 is a published short alias for Astra. Do not guess that
	// gpt-6.2, gpt-6.3 or future version-only names have the same default.
	if m[1] == "6" {
		return "astra"
	}
	return ""
}

func poolAstra(models ...string) bool {
	for _, model := range models {
		if CodexPoolModelFamily(lastOpenAIModelSegment(model)) == "astra" {
			return true
		}
	}
	return false
}

func poolModelBlocked(a *Account, model string, compact bool) bool {
	if a == nil || !a.IsOpenAIOAuth() || !accountPoolPolicy(a).AstraDenied {
		return false
	}
	return poolAstra(model, resolveOpenAIAccountUpstreamModelForRequest(a, model, compact))
}

func (s *OpenAIGatewayService) markUnsupportedPoolAttempt(a *Account) {
	if a == nil || !a.IsOpenAIOAuth() {
		return
	}
	if sink, ok := s.usageLogRepo.(poolEventSink); ok && sink.PoolEventsEnabled() {
		sink.BeginPoolAttempt(a.ID, CodexPoolGeneration(a), time.Now().UTC().Truncate(time.Microsecond))
	}
}

type poolOriginalModelKey struct{}

// WithCodexPoolOriginalModel preserves the client name across channel mapping.
func WithCodexPoolOriginalModel(ctx context.Context, model string) context.Context {
	return context.WithValue(ctx, poolOriginalModelKey{}, strings.TrimSpace(model))
}
func poolOriginalModels(ctx context.Context) (string, string) {
	if ctx == nil {
		return "", ""
	}
	original, _ := ctx.Value(poolOriginalModelKey{}).(string)
	public, _ := RequestedPublicModelFromContext(ctx)
	return original, public
}

type poolAstraReader interface {
	PoolAstraDenied(context.Context, int64) (bool, error)
}

const poolReadTimeout = 100 * time.Millisecond

type poolAstraGuard uint8

const (
	// Production instances explicitly select one mode at construction.
	poolGuardRequired poolAstraGuard = iota + 1
	poolGuardEmpty
)

func poolPolicyWritesEnabled() bool {
	return os.Getenv("SUB2API_CODEX_POOL_POLICY_ENABLED") == "true"
}

// A disabled writer alone proves nothing about durable restrictions. Probe
// once on startup, including soft-deleted accounts that could later return.
// An unknown result keeps per-send verification, independent of telemetry.
func bootstrapPoolGuard(repo AccountRepository, enabled bool) poolAstraGuard {
	if enabled {
		return poolGuardRequired
	}
	probe, ok := repo.(interface {
		PoolAstraRestrictionsExist(context.Context) (bool, error)
	})
	if ok {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		exists, err := probe.PoolAstraRestrictionsExist(ctx)
		if err == nil && ctx.Err() == nil {
			if !exists {
				return poolGuardEmpty
			}
			return poolGuardRequired
		}
	}
	slog.Warn("codex_pool_policy_probe_unavailable")
	return poolGuardRequired
}

var (
	errPoolModelDenied       = errors.New("model unavailable for this account")
	errPoolPolicyUnavailable = errors.New("model policy temporarily unavailable")
)

// Before any output, a newly restricted account can be skipped. A storage
// outage is shared: stop instead of retrying across the entire account pool.
// Neither is an upstream account-health failure.
func poolSendFailure(cause error) error {
	f := &UpstreamFailoverError{StatusCode: http.StatusServiceUnavailable, ClientStatusCode: http.StatusServiceUnavailable,
		Stage: GatewayFailureStageRequestCompatibility, Scope: GatewayFailureScopeAccount, Reason: "pool_astra_denied",
		NextAccountAction: NextAccountRetry, ClientMessage: "Model temporarily unavailable"}
	if cause == errPoolPolicyUnavailable {
		f.Scope, f.Reason, f.NextAccountAction = GatewayFailureScopeProvider, "pool_policy_unavailable", NextAccountStop
	}
	return fmt.Errorf("%w: %w", cause, f)
}

// Recheck only potentially affected sends, including each retry and WS turn.
// A cache snapshot/long-lived session may predate a committed restriction.
func (s *OpenAIGatewayService) checkPoolSend(ctx context.Context, a *Account, models ...string) error {
	if a == nil || !a.IsOpenAIOAuth() {
		return nil
	}
	original, public := poolOriginalModels(ctx)
	if !poolAstra(models...) && !poolAstra(original, public) {
		return nil
	}
	if accountPoolPolicy(a).AstraDenied {
		return poolSendFailure(errPoolModelDenied)
	}
	if s.poolGuard == poolGuardEmpty {
		return nil
	}
	repo, ok := s.accountRepo.(poolAstraReader)
	if !ok && s.poolGuard != poolGuardRequired {
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, poolReadTimeout)
	defer cancel()
	var denied bool
	var err error
	if ok {
		denied, err = repo.PoolAstraDenied(readCtx, a.ID)
	} else if s.accountRepo != nil {
		// Alternative repositories still have to verify the current row.
		var fresh *Account
		fresh, err = s.accountRepo.GetByID(readCtx, a.ID)
		if fresh == nil || fresh.ID != a.ID || !fresh.IsOpenAIOAuth() {
			err = errPoolPolicyUnavailable
		} else {
			denied = accountPoolPolicy(fresh).AstraDenied
		}
	} else {
		err = errPoolPolicyUnavailable
	}
	if err != nil || readCtx.Err() != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.WarnContext(ctx, "codex_pool_policy_read_failed", "account_id", a.ID, "timeout", errors.Is(readCtx.Err(), context.DeadlineExceeded))
		return poolSendFailure(errPoolPolicyUnavailable)
	}
	if denied {
		return poolSendFailure(errPoolModelDenied)
	}
	return nil
}
