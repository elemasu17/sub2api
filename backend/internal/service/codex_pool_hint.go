package service

import (
	"context"
	"log/slog"
	"os"
	"slices"
	"time"
)

// Deliberately opt-in and limited to the legacy scheduler. An unknown mode
// cannot change the existing order. Advanced scores and sticky affinity stand.
var codexPoolKickMode = os.Getenv("SUB2API_CODEX_POOL_KICK_MODE")

func poolKickCandidate(a *Account, group int64, now time.Time) (time.Time, bool) {
	if a == nil || !a.IsOpenAIOAuth() || a.IsShadow() || !slices.Contains(a.GroupIDs, group) || !a.IsSchedulable() {
		return time.Time{}, false
	}
	p := accountPoolPolicy(a)
	if p.AstraDenied || p.BasePriority != nil || p.HintUntil == nil || p.KickAt == nil || !now.Before(*p.HintUntil) || p.HintUntil.After(*p.KickAt) || p.HintUntil.After(now.Add(15*time.Minute)) {
		return time.Time{}, false
	}
	return *p.KickAt, true
}

// Only compare consecutive candidates with matching routing, priority, cost,
// compact capability and load. Never move through an unhinted candidate.
func comparePoolKick(mode string, now time.Time, groupID *int64, model string, compact bool, rates openAILegacyUpstreamRateOrder, order []accountWithLoad) (comparisons, changes int) {
	if (mode != "shadow" && mode != "experiment") || groupID == nil || *groupID <= 0 || model == "" || len(order) < 2 {
		return
	}
	for i := 0; i < len(order)-1; {
		first := order[i]
		bestTime, ok := poolKickCandidate(first.account, *groupID, now)
		if !ok {
			i++
			continue
		}
		best := i
		firstTarget := resolveOpenAIAccountUpstreamModelForRequest(first.account, model, compact)
		j := i + 1
		for ; j < len(order); j++ {
			item := order[j]
			kick, eligible := poolKickCandidate(item.account, *groupID, now)
			if !eligible || item.account.Priority != first.account.Priority || rates.compare(item.account, first.account) != 0 ||
				compact && openAICompactSupportTier(item.account) != openAICompactSupportTier(first.account) ||
				(first.loadInfo == nil) != (item.loadInfo == nil) || first.loadInfo != nil && (first.loadInfo.LoadRate != item.loadInfo.LoadRate || first.loadInfo.WaitingCount != item.loadInfo.WaitingCount) ||
				firstTarget != resolveOpenAIAccountUpstreamModelForRequest(item.account, model, compact) {
				break
			}
			comparisons++
			if kick.Before(bestTime) {
				bestTime = kick
				best = j
			}
		}
		if best != i {
			changes++
			if mode == "experiment" {
				selected := order[best]
				copy(order[i+1:best+1], order[i:best])
				order[i] = selected
			}
		}
		i = j
	}
	if comparisons > 0 {
		slog.Debug("codex_pool_kick_comparison", "mode", mode, "comparisons", comparisons, "changed_first", changes)
	}
	return
}

type poolHintReader interface {
	PoolHintsCurrent(context.Context, int64, []int64, []int64, []int64) (bool, error)
}

// Do not let a stale bucket apply a withdrawn hint. Only opt-in pools with
// multiple live hints pay for a single bounded, indexed version read.
func (s *OpenAIGatewayService) orderPoolKick(ctx context.Context, groupID *int64, model string, compact bool, rates openAILegacyUpstreamRateOrder, order []accountWithLoad) {
	if groupID == nil || len(order) < 2 || codexPoolKickMode != "shadow" && codexPoolKickMode != "experiment" {
		return
	}
	repo, ok := s.accountRepo.(poolHintReader)
	if !ok {
		return
	}
	now := time.Now()
	var ids, versions, priorities []int64
	for _, item := range order {
		if _, ok := poolKickCandidate(item.account, *groupID, now); !ok {
			continue
		}
		if len(ids) >= 100 {
			return
		}
		ids = append(ids, item.account.ID)
		versions = append(versions, accountPoolPolicy(item.account).Version)
		priorities = append(priorities, int64(item.account.Priority))
	}
	if len(ids) < 2 {
		return
	}
	check, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	current, err := repo.PoolHintsCurrent(check, *groupID, ids, versions, priorities)
	if err != nil || !current {
		return
	}
	comparePoolKick(codexPoolKickMode, time.Now(), groupID, model, compact, rates, order)
}

func (s *OpenAIGatewayService) orderPoolKickAccounts(ctx context.Context, groupID *int64, model string, compact bool, rates openAILegacyUpstreamRateOrder, accounts []*Account) {
	if codexPoolKickMode != "shadow" && codexPoolKickMode != "experiment" {
		return
	}
	order := make([]accountWithLoad, len(accounts))
	for i, a := range accounts {
		order[i].account = a
	}
	s.orderPoolKick(ctx, groupID, model, compact, rates, order)
	for i, item := range order {
		accounts[i] = item.account
	}
}
