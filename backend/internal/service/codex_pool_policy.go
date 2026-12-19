package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/lib/pq"
)

const CodexPoolPolicyKey = "codex_pool_policy"

type poolPolicy struct {
	Version      int64      `json:"version"`
	AstraDenied  bool       `json:"astra_denied"`
	BasePriority *int       `json:"base_priority"`
	BaseGroups   []int64    `json:"base_groups,omitempty"`
	KickAt       *time.Time `json:"kick_at"`
	HintUntil    *time.Time `json:"hint_until"`
}

type PoolDowngrade struct {
	CredentialGeneration string    `json:"credential_generation"`
	EventID              string    `json:"event_id"`
	ObservedAt           time.Time `json:"observed_at"`
	Requested            string    `json:"requested_model"`
	Sent                 string    `json:"sent_model"`
	Response             string    `json:"response_model"`
}

type PoolPolicyView struct {
	CredentialGeneration string         `json:"credential_generation"`
	AccountID            int64          `json:"account_id"`
	Revision             string         `json:"revision"`
	Groups               []int64        `json:"group_ids"`
	Priority             int            `json:"priority"`
	Schedulable          bool           `json:"schedulable"`
	AstraDenied          bool           `json:"astra_denied"`
	Demoted              bool           `json:"demoted"`
	BasePriority         *int           `json:"base_priority"`
	KickAt               *time.Time     `json:"kick_at"`
	HintUntil            *time.Time     `json:"hint_until"`
	CatalogVersion       int            `json:"catalog_version"`
	CanDemote            bool           `json:"can_demote"`
	LastDowngrade        *PoolDowngrade `json:"last_downgrade"`
}

type PoolPolicyCommand struct {
	ExpectedGeneration string     `json:"expected_credential_generation"`
	ExpectedRevision   string     `json:"expected_revision"`
	Team5XConfirmed    bool       `json:"team5x_confirmed"`
	Action             string     `json:"action"`
	OperatorReviewed   bool       `json:"operator_reviewed"`
	ReviewID           string     `json:"review_id"`
	Groups             []int64    `json:"group_ids"`
	KickAt             *time.Time `json:"kick_at"`
	HintUntil          *time.Time `json:"hint_until"`
}

var poolReviewID = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

func (c PoolPolicyCommand) Valid() bool {
	if !c.Team5XConfirmed || len(c.ExpectedGeneration) != 64 || c.ExpectedRevision == "" || !slices.Contains([]string{"deny_astra", "allow_astra", "demote", "restore", "hint", "withdraw_hint"}, c.Action) {
		return false
	}
	if c.Action == "allow_astra" {
		if !c.OperatorReviewed || !poolReviewID.MatchString(c.ReviewID) {
			return false
		}
	} else if c.OperatorReviewed || c.ReviewID != "" {
		return false
	}
	if c.Action == "hint" {
		if c.KickAt == nil || c.HintUntil == nil || c.HintUntil.After(*c.KickAt) {
			return false
		}
	} else if c.KickAt != nil || c.HintUntil != nil {
		return false
	}
	if c.Action == "restore" {
		return teamPoolGroups(c.Groups)
	}
	return c.Groups == nil
}

func sortedPoolGroups(ids []int64) []int64 {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}
func teamPoolGroups(ids []int64) bool {
	groups := sortedPoolGroups(ids)
	for _, allowed := range [][]int64{{2, 12, 14}, {2, 11, 12, 14, 15}, {2, 5, 9, 11, 12, 14, 15, 16}, {2, 5, 9, 16}} {
		if slices.Equal(groups, allowed) {
			return true
		}
	}
	return false
}
func poolConflict() error {
	return infraerrors.Conflict("POOL_CONFLICT", "号池版本或状态已变更，请重新核验")
}
func poolForbidden() error { return infraerrors.Forbidden("POOL_FORBIDDEN", "号池操作未授权") }

func accountPoolPolicy(a *Account) poolPolicy {
	if a == nil || a.Extra[CodexPoolPolicyKey] == nil {
		return poolPolicy{}
	}
	data, err := json.Marshal(a.Extra[CodexPoolPolicyKey])
	var state poolPolicy
	if err != nil || json.Unmarshal(data, &state) != nil || state.Version < 1 {
		return poolPolicy{Version: -1, AstraDenied: true}
	}
	return state
}

func poolAccount(a *Account) bool {
	return a != nil && a.IsOpenAIOAuth() && !a.IsShadow() && !a.IsOpenAIAgentIdentity() && !a.IsOpenAIPersonalAccessToken()
}
func poolTeam(a *Account) bool {
	return poolAccount(a) && strings.EqualFold(strings.TrimSpace(a.GetCredential("plan_type")), "self_serve_business_prolite")
}

func poolReadable(p adminaccess.Policy, r adminaccess.Account) bool {
	for _, perm := range []string{"accounts.read", "accounts.pool-policy", "accounts.identity.read", "openai.quota.read"} {
		if !p.AllowsAccount(perm, r) {
			return false
		}
	}
	for _, g := range r.GroupIDs {
		if !p.AllowsGroup("accounts.read", r, g) {
			return false
		}
	}
	return len(r.GroupIDs) > 0
}

// Check reachability in BOTH directions. A grant on one shared group cannot
// authorize stripping unrelated groups, or make a later restore impossible.
func poolGroupScope(p adminaccess.Policy, r adminaccess.Account, groups []int64) bool {
	target := r
	target.GroupIDs = groups
	for _, side := range []adminaccess.Account{r, target} {
		if !poolReadable(p, side) {
			return false
		}
		for _, perm := range []string{"accounts.schedule", "accounts.status", "accounts.credentials", "accounts.models.write", "accounts.delete", "accounts.recover", "accounts.usage.read", "accounts.stats.read"} {
			if !p.AllowsAccount(perm, side) {
				return false
			}
		}
		for _, id := range slices.Concat(r.GroupIDs, groups) {
			if !p.AllowsGroup("accounts.groups", side, id) {
				return false
			}
		}
	}
	return true
}

// Called under the same row lock as the policy read or write. The
// account counter tracks control changes, while the group binding rows
// distinguish a rebind even when membership returns to the original set.
func poolRevision(ctx context.Context, client *dbent.Client, id int64) (string, error) {
	rows, err := client.QueryContext(ctx, `SELECT a.codex_pool_revision::text || '/' ||
 COALESCE((SELECT string_agg(g.group_id::text || ':' || g.priority::text || ':' ||
 extract(epoch FROM g.created_at)::text, ',' ORDER BY g.group_id)
 FROM account_groups g WHERE g.account_id=a.id),'')
 FROM accounts a WHERE a.id=$1 AND a.deleted_at IS NULL`, id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", poolConflict()
	}
	var version string
	if err := rows.Scan(&version); err != nil {
		return "", err
	}
	return version, rows.Err()
}

func poolView(a *Account, state poolPolicy, last *PoolDowngrade, version string) *PoolPolicyView {
	v := &PoolPolicyView{LastDowngrade: last, CredentialGeneration: CodexPoolGeneration(a), AccountID: a.ID, Groups: sortedPoolGroups(a.GroupIDs), Priority: a.Priority, Schedulable: a.Schedulable,
		AstraDenied: state.AstraDenied, Demoted: state.BasePriority != nil, BasePriority: state.BasePriority, KickAt: state.KickAt, HintUntil: state.HintUntil, CatalogVersion: 1}
	// Bind the latest strong evidence as well as the monotonic control revision.
	raw, _ := json.Marshal([]any{v, version, state.Version})
	v.Revision = fmt.Sprintf("%x", sha256.Sum256(raw))
	return v
}

func (s *adminServiceImpl) poolCanDemote(ctx context.Context, client *dbent.Client, a *Account, p adminaccess.Policy) (bool, error) {
	if cached, ok := openAIAdvancedSchedulerSettingCache.Load().(*cachedOpenAIAdvancedSchedulerSetting); ok && cached != nil && cached.enabled && cached.expiresAt > time.Now().UnixNano() {
		return false, nil
	}
	if !poolTeam(a) || !teamPoolGroups(a.GroupIDs) || a.Priority < 0 || a.Priority > 2147483637 || s.cfg.UsesSharedSimpleModePool() || !poolGroupScope(p, scopedAccountResource(a), []int64{5}) {
		return false, nil
	}
	// Only the legacy priority order is certified. Do not assume the advanced
	// scheduler's live weight or permit a disabled/non-OpenAI destination.
	rows, err := client.QueryContext(ctx, `SELECT EXISTS(SELECT 1 FROM groups WHERE id=5 AND platform='openai' AND status='active' AND deleted_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM settings WHERE key=$1 AND lower(trim(value))='true')`, openAIAdvancedSchedulerSettingKey)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var ok bool
	if !rows.Next() {
		return false, poolConflict()
	}
	err = rows.Scan(&ok)
	return ok, err
}

func (s *adminServiceImpl) CodexPoolPolicy(ctx context.Context, id int64, cmd *PoolPolicyCommand) (*PoolPolicyView, error) {
	principal := adminaccess.RestrictedFromContext(ctx)
	if principal == nil || id <= 0 || cmd != nil && !cmd.Valid() {
		return nil, poolForbidden()
	}
	p := principal.Policy
	var out *PoolPolicyView
	_, err := s.scopedAdminAccountTransaction(ctx, id, false, cmd != nil, func(ctx context.Context) (*Account, error) {
		a, err := s.accountRepo.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if !poolAccount(a) || !poolReadable(p, scopedAccountResource(a)) {
			return nil, infraerrors.NotFound("POOL_NOT_FOUND", "账户不存在")
		}
		client := dbent.TxFromContext(ctx).Client()
		state := accountPoolPolicy(a)
		if state.Version < 0 {
			return nil, poolConflict()
		}
		generation := CodexPoolGeneration(a)
		var last *PoolDowngrade
		var historicalGroup int64
		if p.AllowsAccount("accounts.stats.read", scopedAccountResource(a)) {
			last, historicalGroup, err = readPoolDowngrade(ctx, client, id, generation)
			if err != nil {
				return nil, err
			}
		}
		if last != nil && !poolDowngradeVisible(p, scopedAccountResource(a), historicalGroup) {
			// Do not disclose a historical group or reinterpret a hidden
			// incident as a clean review. Never fall back to an older event.
			if cmd != nil && cmd.Action != "deny_astra" && cmd.Action != "withdraw_hint" {
				return nil, poolForbidden()
			}
			last = nil
		}
		version, err := poolRevision(ctx, client, id)
		if err != nil {
			return nil, err
		}
		before := poolView(a, state, last, version)
		if before.CredentialGeneration == "" {
			return nil, poolConflict()
		}
		shadows, err := s.accountRepo.ListShadowsByParent(ctx, id)
		if err != nil {
			return nil, err
		}
		if len(shadows) == 0 && !before.Demoted {
			before.CanDemote, err = s.poolCanDemote(ctx, client, a, p)
			if err != nil {
				return nil, err
			}
		}
		out = before
		if cmd != nil {
			if !p.AllowsAccount("accounts.stats.read", scopedAccountResource(a)) || !poolTeam(a) || len(shadows) != 0 || !p.AllowsAccount("accounts.status", scopedAccountResource(a)) {
				return nil, poolForbidden()
			}
			if cmd.ExpectedRevision != before.Revision || cmd.ExpectedGeneration != before.CredentialGeneration {
				return nil, poolConflict()
			}
			next, groups, priority, err := planPoolChange(a, state, before, p, *cmd, time.Now())
			if err != nil {
				return nil, err
			}
			if cmd.Action == "deny_astra" && !state.AstraDenied && !s.poolPolicyEnabled {
				return nil, infraerrors.Conflict("POOL_POLICY_DISABLED", "中转尚未启用新增模型限制")
			}
			if cmd.Action == "allow_astra" {
				result, err := client.ExecContext(ctx, "INSERT INTO codex_pool_reviews(account_id,review_id) VALUES($1,$2) ON CONFLICT DO NOTHING", id, cmd.ReviewID)
				if err != nil {
					return nil, err
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					return nil, poolConflict()
				}
			}
			if !slices.Equal(groups, before.Groups) {
				if err := s.bindPoolGroups(ctx, client, id, groups); err != nil {
					return nil, err
				}
			}
			raw, err := json.Marshal(next)
			if err != nil {
				return nil, err
			}
			if priority != before.Priority {
				_, err = client.ExecContext(ctx, `UPDATE accounts SET codex_pool_policy=$2::jsonb,priority=$3,updated_at=clock_timestamp() WHERE id=$1 AND deleted_at IS NULL`, id, string(raw), priority)
			} else {
				_, err = client.ExecContext(ctx, `UPDATE accounts SET codex_pool_policy=$2::jsonb,updated_at=clock_timestamp() WHERE id=$1 AND deleted_at IS NULL`, id, string(raw))
			}
			if err != nil {
				return nil, err
			}
			if _, err = client.ExecContext(ctx, `INSERT INTO scheduler_outbox(event_type,account_id) VALUES($1,$2)`, SchedulerOutboxEventAccountChanged, id); err != nil {
				return nil, err
			}
			a, err = s.accountRepo.GetByID(ctx, id)
			if err != nil {
				return nil, err
			}
			actual := accountPoolPolicy(a)
			version, err = poolRevision(ctx, client, id)
			if err != nil {
				return nil, err
			}
			out = poolView(a, actual, last, version)
			if !poolReadable(p, scopedAccountResource(a)) || out.CredentialGeneration != before.CredentialGeneration || out.Priority != priority || !slices.Equal(out.Groups, groups) || out.Schedulable != before.Schedulable || actual.Version != next.Version || actual.AstraDenied != next.AstraDenied || out.Demoted != (next.BasePriority != nil) {
				return nil, poolConflict()
			}
			if !out.Demoted {
				out.CanDemote, err = s.poolCanDemote(ctx, client, a, p)
				if err != nil {
					return nil, err
				}
			}
		}
		return a, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *adminServiceImpl) bindPoolGroups(ctx context.Context, client *dbent.Client, id int64, groups []int64) error {
	rows, err := client.QueryContext(ctx, `SELECT id FROM groups WHERE id=ANY($1) AND platform='openai' AND status='active' AND deleted_at IS NULL ORDER BY id FOR SHARE`, pq.Array(groups))
	if err != nil {
		return err
	}
	var count int
	for rows.Next() {
		count++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if count != len(groups) {
		return poolConflict()
	}
	if err := s.ValidateAccountGroupBindings(ctx, groups); err != nil {
		return err
	}
	if err := s.checkMixedChannelRisk(ctx, id, PlatformOpenAI, groups); err != nil {
		return err
	}
	return s.accountRepo.BindGroups(ctx, id, groups)
}

func planPoolChange(a *Account, state poolPolicy, v *PoolPolicyView, p adminaccess.Policy, c PoolPolicyCommand, now time.Time) (poolPolicy, []int64, int, error) {
	r := scopedAccountResource(a)
	groups, priority := v.Groups, v.Priority
	reject := func(err error) (poolPolicy, []int64, int, error) { return poolPolicy{}, nil, 0, err }
	if c.Action != "hint" && c.Action != "withdraw_hint" && a.Schedulable {
		return reject(poolConflict())
	}
	if c.Action != "deny_astra" && state.BasePriority != nil && (!slices.Equal(v.Groups, []int64{5}) || priority != *state.BasePriority+10) {
		return reject(poolConflict())
	}
	switch c.Action {
	case "deny_astra", "allow_astra":
		if !p.AllowsAccount("accounts.models.write", r) || c.Action == "allow_astra" && !p.AllowsAccount("accounts.pool-review", r) {
			return reject(poolForbidden())
		}
		if c.Action == "allow_astra" && !state.AstraDenied {
			return reject(poolConflict())
		}
		state.AstraDenied = c.Action == "deny_astra"
	case "demote":
		if state.BasePriority == nil {
			if !poolGroupScope(p, r, []int64{5}) {
				return reject(poolForbidden())
			}
			if !v.CanDemote {
				return reject(poolConflict())
			}
			state.BaseGroups = v.Groups
			state.BasePriority = &v.Priority
			groups = []int64{5}
			priority += 10
		} else if !poolGroupScope(p, r, state.BaseGroups) {
			return reject(poolForbidden())
		}
	case "restore":
		if state.BasePriority == nil {
			return reject(poolConflict())
		}
		if !poolGroupScope(p, r, c.Groups) {
			return reject(poolForbidden())
		}
		groups = sortedPoolGroups(c.Groups)
		priority = *state.BasePriority
		state.BaseGroups = nil
		state.BasePriority = nil
	case "hint", "withdraw_hint":
		if !p.AllowsAccount("accounts.schedule", r) {
			return reject(poolForbidden())
		}
		if c.Action == "hint" {
			if v.LastDowngrade != nil || !a.IsSchedulable() || !teamPoolGroups(groups) || state.AstraDenied || state.BasePriority != nil || !c.HintUntil.After(now) || c.HintUntil.After(now.Add(15*time.Minute)) {
				return reject(poolConflict())
			}
			kick, until := c.KickAt.UTC(), c.HintUntil.UTC()
			state.KickAt = &kick
			state.HintUntil = &until
		}
	default:
		return reject(poolForbidden())
	}
	if c.Action != "hint" {
		state.KickAt = nil
		state.HintUntil = nil
	}
	state.Version++
	return state, groups, priority, nil
}

func poolDowngradeVisible(p adminaccess.Policy, a adminaccess.Account, group int64) bool {
	for _, perm := range []string{"accounts.stats.read", "accounts.read", "accounts.identity.read", "openai.quota.read"} {
		if !p.AllowsGroup(perm, a, group) {
			return false
		}
	}
	return true
}

func readPoolDowngrade(ctx context.Context, client *dbent.Client, id int64, generation string) (*PoolDowngrade, int64, error) {
	if generation == "" {
		return nil, 0, nil
	}
	rows, err := client.QueryContext(ctx, `SELECT event_id::text,occurred_at,requested_model,mapped_model,sent_model,response_model,credential_generation,coalesce(group_id,0)
 FROM pool_events WHERE account_id=$1 AND credential_generation=$2 AND kind='astra_to_luna'
 AND catalog_version=1 AND outcome='mismatch' AND terminal AND NOT conflict AND occurred_at >= now()-interval '24 hours' AND occurred_at<now()
 ORDER BY occurred_at DESC,seq DESC LIMIT 1`, id, generation)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	if rows.Next() {
		d := new(PoolDowngrade)
		var mapped string
		var group int64
		if err := rows.Scan(&d.EventID, &d.ObservedAt, &d.Requested, &mapped, &d.Sent, &d.Response, &d.CredentialGeneration, &group); err != nil {
			return nil, 0, err
		}
		if CodexPoolModelFamily(mapped) == "astra" && CodexPoolModelFamily(d.Requested) == "astra" && CodexPoolModelFamily(d.Sent) == "astra" && CodexPoolModelFamily(d.Response) == "luna" {
			d.ObservedAt = d.ObservedAt.UTC()
			return d, group, nil
		}
	}
	return nil, 0, rows.Err()
}
