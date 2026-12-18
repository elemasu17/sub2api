package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/stretchr/testify/require"
)

func syntheticPoolActor(id int64, state poolPolicy) *Account {
	return &Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, GroupIDs: []int64{2, 12, 14},
		Credentials: map[string]any{"plan_type": "self_serve_business_prolite", "chatgpt_account_id": "test-account", "access_token": "synthetic-test"},
		Extra:       map[string]any{CodexPoolPolicyKey: state}}
}

func TestCodexPoolFamilyAndMatching(t *testing.T) {
	ctx := context.Background()
	a := syntheticPoolActor(1, poolPolicy{Version: 1, AstraDenied: true})
	for _, model := range []string{"gpt-6", "gpt-6-astra", "provider/GPT-6.2_ASTRA_HIGH", "gpt-6.3-astra-openai-compact", "gpt-7.12-astra-2028-02-29-xhigh-compact"} {
		require.Equal(t, "astra", CodexPoolModelFamily(model), model)
		require.False(t, a.IsModelSupported(model))
		require.False(t, openAISchedulingModelSupported(ctx, a, model, true))
		require.False(t, isOpenAICompatibleAccountEligibleForRequestBeforeProfit(ctx, a, PlatformOpenAI, model, false, OpenAIEndpointCapabilityResponses))
	}
	for _, model := range []string{"fake-astra", "gpt-6.2-astraish", "gpt-6-astra-previewxxx", "gpt-6.2", "gpt-6-sol", "gpt-6-astra-2026-02-29", "gpt-6.2-sol-astra"} {
		require.Empty(t, CodexPoolModelFamily(model), model)
	}
	require.Equal(t, "luna", CodexPoolModelFamily("gpt-5.6-luna"))
	require.True(t, a.IsModelSupported("gpt-6-luna"))
	a.Credentials["model_mapping"] = map[string]any{"short": "gpt-6.3-astra", "wild-*": "gpt-6", "gpt-6-astra": "gpt-6-luna", "gpt-6-luna": "gpt-6-luna"}
	a.Credentials["compact_model_mapping"] = map[string]any{"gpt-6-luna": "gpt-6.2-astra"}
	for _, m := range []string{"short", "wild-x", "gpt-6-astra"} {
		require.False(t, a.IsModelSupported(m), m)
	}
	require.True(t, a.IsModelSupported("gpt-6-luna"))
	require.False(t, openAISchedulingModelSupported(ctx, a, "gpt-6-luna", true))
	require.False(t, openAISchedulingModelSupported(WithCodexPoolOriginalModel(ctx, "gpt-6"), a, "gpt-6-luna", false))
	a.Extra["openai_passthrough"] = true
	require.False(t, a.IsModelSupported("gpt-6"))
	require.True(t, a.IsModelSupported("gpt-6-luna"))
	a.Type = AccountTypeAPIKey
	require.True(t, a.IsModelSupported("gpt-6"))
}

type poolSendRepo struct {
	AccountRepository
	denied bool
	err    error
	reads  int
}

func (r *poolSendRepo) PoolAstraDenied(context.Context, int64) (bool, error) {
	r.reads++
	return r.denied, r.err
}

func TestCodexPoolSendChecksStaleSnapshotsAndEachTurn(t *testing.T) {
	a := syntheticPoolActor(2, poolPolicy{Version: 1})
	repo := &poolSendRepo{}
	s := &OpenAIGatewayService{accountRepo: repo}
	ctx := context.Background()
	require.NoError(t, s.checkPoolSend(ctx, a, "alias", "gpt-6"))
	repo.denied = true
	require.ErrorIs(t, s.checkPoolSend(ctx, a, "alias", "gpt-6"), errPoolModelDenied)
	require.ErrorIs(t, s.checkPoolSend(WithCodexPoolOriginalModel(ctx, "gpt-6-astra"), a, "gpt-6-luna"), errPoolModelDenied)
	repo.err = errors.New("unavailable")
	repo.denied = false
	require.ErrorIs(t, s.checkPoolSend(ctx, a, "gpt-7-astra"), errPoolPolicyUnavailable)
	require.NoError(t, s.checkPoolSend(ctx, a, "gpt-6-luna"))
	require.Equal(t, 4, repo.reads)
}

func TestCodexPoolKickShadowExperiment(t *testing.T) {
	now := time.Now()
	group := int64(2)
	later, earlier, until := now.Add(time.Hour), now.Add(time.Minute*30), now.Add(time.Minute*10)
	fresh := func() []accountWithLoad {
		a := syntheticPoolActor(1, poolPolicy{Version: 1, KickAt: &later, HintUntil: &until})
		b := syntheticPoolActor(2, poolPolicy{Version: 1, KickAt: &earlier, HintUntil: &until})
		return []accountWithLoad{{account: a, loadInfo: &AccountLoadInfo{}}, {account: b, loadInfo: &AccountLoadInfo{}}}
	}
	order := fresh()
	compare := func(mode string, at time.Time) (int, int) {
		return comparePoolKick(mode, at, &group, "gpt-6-luna", false, openAILegacyUpstreamRateOrder{}, order)
	}
	for _, mode := range []string{"", "off", "unknown"} {
		n, _ := compare(mode, now)
		require.Zero(t, n)
	}
	n, changed := compare("shadow", now)
	require.Equal(t, 1, n)
	require.Equal(t, 1, changed)
	require.Equal(t, int64(1), order[0].account.ID)
	compare("experiment", now)
	require.Equal(t, int64(2), order[0].account.ID)
	order = fresh()
	compare("experiment", until)
	require.Equal(t, int64(1), order[0].account.ID)
	for _, block := range []func(accountWithLoad){
		func(b accountWithLoad) { b.account.Priority++ },
		func(b accountWithLoad) { b.loadInfo.LoadRate++ },
		func(b accountWithLoad) { b.account.GroupIDs = []int64{5} },
		func(b accountWithLoad) { b.account.RateLimitResetAt = &until },
		func(b accountWithLoad) { b.account.Schedulable = false },
		func(b accountWithLoad) { delete(b.account.Extra, CodexPoolPolicyKey) },
		func(b accountWithLoad) {
			p := accountPoolPolicy(b.account)
			p.AstraDenied = true
			b.account.Extra[CodexPoolPolicyKey] = p
		},
		func(b accountWithLoad) {
			b.account.Credentials["model_mapping"] = map[string]any{"gpt-6-luna": "gpt-6-sol"}
		},
	} {
		order = fresh()
		block(order[1])
		n, _ = compare("experiment", now)
		require.Zero(t, n)
		require.Equal(t, int64(1), order[0].account.ID)
	}
}

func TestCodexPoolGenerationAndRevision(t *testing.T) {
	a := syntheticPoolActor(1, poolPolicy{Version: 1})
	v := poolView(a, accountPoolPolicy(a), nil, "1")
	require.Len(t, v.CredentialGeneration, 64)
	require.NotEqual(t, v.Revision, poolView(a, accountPoolPolicy(a), &PoolDowngrade{EventID: "later"}, "1").Revision)
	a.Credentials["access_token"] = "synthetic-new"
	next := poolView(a, accountPoolPolicy(a), nil, "1")
	require.NotEqual(t, v.Revision, next.Revision)
	require.NotEqual(t, v.CredentialGeneration, next.CredentialGeneration)
	a.ParentAccountID = &a.ID
	require.Empty(t, CodexPoolGeneration(a))
}

func TestCodexPoolGroupPreflight(t *testing.T) {
	a := syntheticPoolActor(7, poolPolicy{Version: 1})
	r := scopedAccountResource(a)
	p := adminaccess.Policy{Rules: []adminaccess.Rule{{GroupIDs: []int64{2, 5, 12, 14}, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"},
		Permissions: []string{"accounts.read", "accounts.pool-policy", "accounts.identity.read", "openai.quota.read", "accounts.usage.read", "accounts.stats.read", "accounts.schedule", "accounts.models.write", "accounts.status", "accounts.delete", "accounts.recover", "accounts.groups", "accounts.credentials"}}}}
	require.True(t, poolGroupScope(p, r, []int64{5}))
	p.Rules[0].GroupIDs = []int64{2, 12, 14}
	require.False(t, poolGroupScope(p, r, []int64{5}))
	p.Rules[0].GroupIDs = []int64{2, 5, 12}
	require.False(t, poolGroupScope(p, r, []int64{5}))
	require.False(t, poolReadable(p, r))
}

type poolGuardTestRepo struct {
	poolSendRepo
	probeErr     error
	exists, wait bool
	probes       int
}

func (r *poolGuardTestRepo) PoolAstraRestrictionsExist(ctx context.Context) (bool, error) {
	r.probes++
	if _, ok := ctx.Deadline(); !ok {
		panic("unbounded startup query")
	}
	return r.exists, r.probeErr
}

func (r *poolGuardTestRepo) PoolAstraDenied(ctx context.Context, id int64) (bool, error) {
	if r.wait {
		if _, ok := ctx.Deadline(); !ok {
			panic("unbounded policy query")
		}
		<-ctx.Done()
		return false, ctx.Err()
	}
	return r.poolSendRepo.PoolAstraDenied(ctx, id)
}

func TestCodexPoolGuardStartupAndTimeout(t *testing.T) {
	ctx := t.Context()
	a := syntheticPoolActor(3, poolPolicy{Version: 1})
	delete(a.Extra, CodexPoolPolicyKey)
	for _, mode := range []string{"", "TRUE", "unknown", "false", "true"} {
		t.Setenv("SUB2API_CODEX_POOL_POLICY_ENABLED", mode)
		repo := &poolGuardTestRepo{}
		s := &OpenAIGatewayService{accountRepo: repo, poolGuard: bootstrapPoolGuard(repo, poolPolicyWritesEnabled())}
		for range 3 {
			require.NoError(t, s.checkPoolSend(ctx, a, "gpt-6"))
		}
		if mode == "true" {
			require.Zero(t, repo.probes)
			require.Equal(t, 3, repo.reads)
		} else {
			require.Equal(t, 1, repo.probes)
			require.Zero(t, repo.reads)
		}
		require.ErrorIs(t, s.checkPoolSend(ctx, syntheticPoolActor(4, poolPolicy{Version: 1, AstraDenied: true}), "gpt-6"), errPoolModelDenied)
	}
	for _, probeErr := range []error{nil, errors.New("store unavailable")} {
		repo := &poolGuardTestRepo{exists: probeErr == nil, probeErr: probeErr}
		repo.denied = true
		s := &OpenAIGatewayService{accountRepo: repo, poolGuard: bootstrapPoolGuard(repo, false)}
		err := s.checkPoolSend(ctx, a, "gpt-6-astra")
		require.ErrorIs(t, err, errPoolModelDenied)
		var failover *UpstreamFailoverError
		require.ErrorAs(t, err, &failover)
		require.True(t, failover.ShouldRetryNextAccount())
		require.False(t, failover.ShouldReportAccountScheduleFailure())
		repo.wait = true
		start := time.Now()
		err = s.checkPoolSend(ctx, a, "gpt-6")
		require.Less(t, time.Since(start), time.Second)
		require.ErrorIs(t, err, errPoolPolicyUnavailable)
		require.NotErrorIs(t, err, errPoolModelDenied)
		require.ErrorAs(t, err, &failover)
		require.False(t, failover.ShouldRetryNextAccount())
		require.False(t, failover.ShouldReportAccountScheduleFailure())
		require.NoError(t, s.checkPoolSend(ctx, a, "gpt-6-luna"))
	}
}

func TestCodexPoolReimportScopeBothDirections(t *testing.T) {
	a := syntheticPoolActor(1, poolPolicy{Version: 1})
	r := scopedAccountResource(a)
	p := adminaccess.Policy{Rules: []adminaccess.Rule{
		{GroupIDs: []int64{2, 5, 12, 14}, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}, Permissions: []string{"accounts.read", "accounts.pool-policy", "accounts.identity.read", "openai.quota.read", "accounts.usage.read", "accounts.stats.read", "accounts.schedule", "accounts.models.write", "accounts.status", "accounts.delete", "accounts.recover", "accounts.groups"}},
		{GroupIDs: []int64{2, 12, 14}, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}, Permissions: []string{"accounts.credentials"}},
	}}
	require.True(t, p.AllowsAccount("accounts.credentials", r))
	require.False(t, poolGroupScope(p, r, []int64{5}))
	r.GroupIDs = []int64{5}
	p.Rules[1].GroupIDs = []int64{5}
	require.False(t, poolGroupScope(p, r, []int64{2, 12, 14}))
	p.Rules[1].GroupIDs = []int64{2, 5, 12, 14}
	require.True(t, poolGroupScope(p, r, []int64{2, 12, 14}))
}

func TestCodexPoolDemoteChecksLiveAdvancedCache(t *testing.T) {
	previous, _ := openAIAdvancedSchedulerSettingCache.Load().(*cachedOpenAIAdvancedSchedulerSetting)
	defer openAIAdvancedSchedulerSettingCache.Store(previous)
	openAIAdvancedSchedulerSettingCache.Store(&cachedOpenAIAdvancedSchedulerSetting{enabled: true, expiresAt: time.Now().Add(time.Minute).UnixNano()})
	a := syntheticPoolActor(7, poolPolicy{Version: 1})
	p := adminaccess.Policy{Rules: []adminaccess.Rule{{AllGroups: true, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}, Permissions: []string{"accounts.read", "accounts.pool-policy", "accounts.identity.read", "openai.quota.read", "accounts.usage.read", "accounts.stats.read", "accounts.schedule", "accounts.models.write", "accounts.status", "accounts.delete", "accounts.recover", "accounts.groups", "accounts.credentials"}}}}
	require.True(t, poolGroupScope(p, scopedAccountResource(a), []int64{5}))
	allowed, err := (&adminServiceImpl{}).poolCanDemote(t.Context(), nil, a, p)
	require.NoError(t, err)
	require.False(t, allowed)
}
