package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/google/uuid"
)

const codexRecoveryPermission = "accounts.codex-auth-recovery"

type CodexAuthProof struct {
	ContractVersion     int    `json:"contract_version"`
	Cause               string `json:"cause"`
	AccountID           int64  `json:"account_id"`
	FailedObservationID string `json:"failed_observation_id"`
	FailedGeneration    string `json:"failed_credential_generation"`
	CurrentGeneration   string `json:"current_credential_generation"`
	Revision            string `json:"revision"`
}
type CodexAuthCommand struct {
	CodexAuthProof
	Status      string  `json:"expected_status"`
	Schedulable *bool   `json:"expected_schedulable"`
	Groups      []int64 `json:"expected_group_ids"`
}
type CodexAuthReceipt struct {
	ContractVersion  int    `json:"contract_version"`
	AccountID        int64  `json:"account_id"`
	PreviousRevision string `json:"previous_revision"`
	Revision         string `json:"revision"`
	Status           string `json:"status"`
	Schedulable      bool   `json:"schedulable"`
}

func recoveryNonce(v string) bool {
	u, err := uuid.Parse(v)
	return err == nil && u.String() == v && u.Version() == 4 && u.Variant() == uuid.RFC4122
}

func (cmd CodexAuthCommand) Valid(id int64) bool {
	rev, err := strconv.ParseInt(cmd.Revision, 10, 64)
	if err != nil || rev <= 0 || strconv.FormatInt(rev, 10) != cmd.Revision || cmd.ContractVersion != 1 ||
		cmd.AccountID != id || id <= 0 || cmd.Cause != "upstream_unauthorized" || !recoveryNonce(cmd.FailedObservationID) ||
		cmd.Status != StatusError || cmd.Schedulable == nil || *cmd.Schedulable || cmd.FailedGeneration == cmd.CurrentGeneration ||
		len(cmd.Groups) == 0 || len(cmd.Groups) > 1000 {
		return false
	}
	for _, g := range []string{cmd.FailedGeneration, cmd.CurrentGeneration} {
		if _, err := hex.DecodeString(g); err != nil || len(g) != 64 || strings.ToLower(g) != g {
			return false
		}
	}
	groups := sortedPoolGroups(cmd.Groups)
	return groups[0] > 0 && len(slices.Compact(groups)) == len(cmd.Groups)
}

// Bind all steps to one restricted principal, its exact policy, account and
// subject. A shared anchor must not let a key reopen hidden memberships.
func recoveryScope(ctx context.Context, a *Account) string {
	p := adminaccess.RestrictedFromContext(ctx)
	if p == nil || p.KeyUpdatedAt.IsZero() || p.CreatorID <= 0 || strings.TrimSpace(p.KeyID) == "" || !poolAccount(a) || a.Status != StatusError || a.Schedulable ||
		len(a.GroupIDs) == 0 || CodexPoolGeneration(a) == "" {
		return ""
	}
	for _, k := range []string{"chatgpt_account_id", "chatgpt_user_id", "access_token"} {
		v, ok := a.Credentials[k].(string)
		if !ok || v == "" || strings.TrimSpace(v) != v {
			return ""
		}
	}
	r := scopedAccountResource(a)
	for _, permission := range []string{codexRecoveryPermission, "accounts.read", "accounts.status", "accounts.identity.read", "accounts.credentials", "openai.quota.read"} {
		for _, id := range r.GroupIDs {
			if !p.Policy.AllowsGroup(permission, r, id) {
				return ""
			}
		}
	}
	raw, _ := json.Marshal([]any{p.KeyID, p.KeyUpdatedAt.UTC(), p.CreatorID, p.Policy, a.ID, a.GetChatGPTAccountID(), a.GetChatGPTUserID()})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// A key may have been rotated, revoked or edited while the request waited
// for the account lock. Pin its non-secret version and creator through commit.
func lockRecoveryGrant(ctx context.Context) error {
	p := adminaccess.RestrictedFromContext(ctx)
	if p == nil || p.KeyUpdatedAt.IsZero() || p.CreatorID <= 0 {
		return recoveryConflict()
	}
	rows, err := dbent.TxFromContext(ctx).Client().QueryContext(ctx, `SELECT k.policy FROM scoped_admin_api_keys k
        JOIN users u ON u.id=k.created_by WHERE k.id=$1 AND k.updated_at=$2 AND k.created_by=$3
        AND k.enabled AND k.revoked_at IS NULL AND k.deleted_at IS NULL
        AND (k.expires_at IS NULL OR k.expires_at>clock_timestamp())
        AND u.status='active' AND u.role='admin' AND u.deleted_at IS NULL FOR SHARE OF k,u`, p.KeyID, p.KeyUpdatedAt, p.CreatorID)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		return recoveryConflict()
	}
	var raw []byte
	var policy adminaccess.Policy
	if err = rows.Scan(&raw); err != nil {
		return err
	}
	if json.Unmarshal(raw, &policy) != nil || !reflect.DeepEqual(policy, p.Policy) {
		return recoveryConflict()
	}
	return nil
}

func recoveryConflict() error {
	return infraerrors.Conflict("CODEX_RECOVERY_CONFLICT", "恢复证明无效或状态已变化")
}

// The scoped PUT must explicitly supply both identity fields and a different
// access grant. Do not infer replacement from merged fields or a refresh alone.
// The DB trigger drops evidence on every other credential mutation.
type codexRotation struct {
	failedGeneration, scope, failedNonce string
	blockedAt, failedAt                  time.Time
}

func takeCodexRotation(ctx context.Context, a *Account, patch map[string]any) (*codexRotation, error) {
	access, _ := patch["access_token"].(string)
	if access == "" || access == a.GetOpenAIAccessToken() || patch["chatgpt_user_id"] != a.GetChatGPTUserID() ||
		patch["chatgpt_account_id"] != a.GetChatGPTAccountID() {
		return nil, nil
	}
	scope := recoveryScope(ctx, a)
	if scope == "" {
		return nil, nil
	}
	if err := lockRecoveryGrant(ctx); err != nil {
		return nil, err
	}
	rows, err := dbent.TxFromContext(ctx).Client().QueryContext(ctx, `DELETE FROM codex_auth_recoveries
        WHERE account_id=$1 AND scope_hash=$2 AND failed_at IS NOT NULL AND rotated_at IS NULL
        RETURNING failed_generation,scope_hash,failed_nonce::text,blocked_at,failed_at`, a.ID, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	r := new(codexRotation)
	return r, rows.Scan(&r.failedGeneration, &r.scope, &r.failedNonce, &r.blockedAt, &r.failedAt)
}
func (r *codexRotation) restore(ctx context.Context, before, after *Account) error {
	if r == nil || r.scope != recoveryScope(ctx, after) || before.GetOpenAIAccessToken() == after.GetOpenAIAccessToken() ||
		before.ErrorMessage != after.ErrorMessage || CodexPoolGeneration(after) == r.failedGeneration {
		return nil
	}
	_, err := dbent.TxFromContext(ctx).Client().ExecContext(ctx, `INSERT INTO codex_auth_recoveries
        (account_id,failed_generation,scope_hash,failed_nonce,blocked_at,failed_at,rotated_at)
        VALUES($1,$2,$3,$4,$5,$6,clock_timestamp())`, after.ID, r.failedGeneration, r.scope, r.failedNonce, r.blockedAt, r.failedAt)
	return err
}

// Invalidate any earlier success BEFORE leaving for the upstream read. Do not
// hold database locks during I/O. Only this exact attempt may complete the CAS.
type CodexAuthAttempt struct {
	id, revision             int64
	nonce, scope, generation string
}

func (s *adminServiceImpl) BeginCodexAuthObservation(ctx context.Context, a *Account, nonce string) (*CodexAuthAttempt, error) {
	scope := recoveryScope(ctx, a)
	if scope == "" {
		return nil, nil
	}
	if !recoveryNonce(nonce) {
		return nil, recoveryConflict()
	}
	var attempt *CodexAuthAttempt
	_, err := s.scopedAdminAccountTransaction(ctx, a.ID, false, false, func(ctx context.Context) (*Account, error) {
		current, err := s.accountRepo.GetByID(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		if recoveryScope(ctx, current) != scope || CodexPoolGeneration(current) != CodexPoolGeneration(a) {
			return nil, recoveryConflict()
		}
		if err := lockRecoveryGrant(ctx); err != nil {
			return nil, err
		}
		client := dbent.TxFromContext(ctx).Client()
		rows, err := client.QueryContext(ctx, `UPDATE codex_auth_recoveries SET accepted_at=NULL,accepted_nonce=NULL,
            revision=nextval('codex_auth_revision_seq') WHERE account_id=$1 AND (scope_hash IS NULL OR scope_hash=$2)
            RETURNING revision`, a.ID, scope)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		if !rows.Next() {
			return current, rows.Err()
		}
		attempt = &CodexAuthAttempt{id: a.ID, scope: scope, nonce: nonce, generation: CodexPoolGeneration(current)}
		if err = rows.Scan(&attempt.revision); err != nil {
			return nil, err
		}
		if err = rows.Close(); err != nil {
			return nil, err
		}
		res, err := client.ExecContext(ctx, `INSERT INTO codex_auth_observation_ids
            (nonce,account_id,scope_hash,generation,attempted_revision) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
			nonce, a.ID, scope, attempt.generation, attempt.revision)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return nil, recoveryConflict()
		}
		return current, nil
	})
	return attempt, err
}

func acceptedCodexUsage(a *Account, u *OpenAIQuotaUsage) bool {
	if u == nil || u.AccountID != a.GetChatGPTAccountID() || u.UserID == "" || u.UserID != a.GetChatGPTUserID() ||
		u.RateLimit == nil || !u.RateLimit.Allowed || u.RateLimit.LimitReached {
		return false
	}
	if u.PlanType != "" && (KnownOpenAIPlan(u.PlanType) == "" || KnownOpenAIPlan(u.PlanType) == "free") {
		return false
	}
	weekly, five := false, false
	for _, w := range []*OpenAIRateLimitWindow{u.RateLimit.PrimaryWindow, u.RateLimit.SecondaryWindow} {
		if w == nil {
			continue
		}
		if w.UsedPercent == nil || !(*w.UsedPercent >= 0 && *w.UsedPercent < 100) {
			return false
		}
		switch w.LimitWindowSeconds {
		case 604800:
			if weekly {
				return false
			}
			weekly = true
		case 18000:
			if five {
				return false
			}
			five = true
		default:
			return false
		}
	}
	return weekly
}

func (s *adminServiceImpl) FinishCodexAuthObservation(ctx context.Context, t *CodexAuthAttempt, u *OpenAIQuotaUsage, readErr error, at time.Time) error {
	if t == nil {
		return nil
	}
	_, err := s.scopedAdminAccountTransaction(ctx, t.id, false, false, func(ctx context.Context) (*Account, error) {
		a, err := s.accountRepo.GetByID(ctx, t.id)
		if err != nil {
			return nil, err
		}
		if recoveryScope(ctx, a) != t.scope || CodexPoolGeneration(a) != t.generation {
			return nil, recoveryConflict()
		}
		if err := lockRecoveryGrant(ctx); err != nil {
			return nil, err
		}
		unauthorized := readErr != nil && infraerrors.Code(readErr) == http.StatusUnauthorized && infraerrors.Reason(readErr) == "OPENAI_QUOTA_UPSTREAM_ERROR"
		accepted := readErr == nil && acceptedCodexUsage(a, u)
		client := dbent.TxFromContext(ctx).Client()
		if unauthorized || accepted {
			outcome := "upstream_accepted"
			if unauthorized {
				outcome = "upstream_unauthorized"
			}
			res, err := client.ExecContext(ctx, `UPDATE codex_auth_observation_ids SET outcome=$6,observed_at=$7
                WHERE nonce=$1 AND account_id=$2 AND scope_hash=$3 AND generation=$4 AND attempted_revision=$5
                AND outcome IS NULL`, t.nonce, t.id, t.scope, t.generation, t.revision, outcome, at)
			if err != nil {
				return nil, err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return nil, recoveryConflict()
			}
		}
		// GW keeps the first failed nonce for the pending owner job. Subsequent
		// failed reads must not silently rebind that job. A new-generation 401
		// voids the old recovery even if a later read succeeds.
		if unauthorized {
			_, err = client.ExecContext(ctx, `DELETE FROM codex_auth_recoveries
                WHERE account_id=$1 AND scope_hash=$2 AND rotated_at IS NOT NULL`, t.id, t.scope)
			if err != nil {
				return nil, err
			}
			_, err = client.ExecContext(ctx, `UPDATE codex_auth_recoveries SET scope_hash=$3,failed_nonce=$4,failed_at=$5,
                failed_generation=$6,revision=nextval('codex_auth_revision_seq')
                WHERE account_id=$1 AND revision=$2 AND failed_at IS NULL AND blocked_at<=$5
                AND $5 BETWEEN clock_timestamp()-interval '60 seconds' AND clock_timestamp()+interval '5 seconds'`,
				t.id, t.revision, t.scope, t.nonce, at, t.generation)
		} else if accepted {
			_, err = client.ExecContext(ctx, `UPDATE codex_auth_recoveries SET accepted_nonce=$3,accepted_at=$4,
                revision=nextval('codex_auth_revision_seq')
                WHERE account_id=$1 AND revision=$2 AND rotated_at<=$4 AND scope_hash=$5
                AND $4 BETWEEN clock_timestamp()-interval '60 seconds' AND clock_timestamp()+interval '5 seconds'`,
				t.id, t.revision, t.nonce, at, t.scope)
		}
		return a, err
	})
	return err
}

// Called under the account and membership locks for BOTH the detail projection
// and the mutation. Runtime blocks are never cleared as part of this operation.
func (s *adminServiceImpl) lockedAuthProof(ctx context.Context, a *Account) (*CodexAuthProof, error) {
	scope := recoveryScope(ctx, a)
	if scope == "" {
		return nil, recoveryConflict()
	}
	now := time.Now()
	for _, key := range []string{"expires_at", "subscription_expires_at"} {
		if a.GetCredential(key) != "" {
			if expiry := a.GetCredentialAsTime(key); expiry == nil || !now.Before(*expiry) {
				return nil, recoveryConflict()
			}
		}
	}
	if a.ErrorMessage == "" || (a.ExpiresAt != nil && !now.Before(*a.ExpiresAt)) ||
		a.IsOpenAITokenExpired() || KnownOpenAIPlan(a.GetCredential("plan_type")) == "free" ||
		accountPoolPolicy(a).Version < 0 || a.RateLimitedAt != nil && a.RateLimitResetAt == nil ||
		a.TempUnschedulableReason != "" && a.TempUnschedulableUntil == nil {
		return nil, recoveryConflict()
	}
	for _, until := range []*time.Time{a.RateLimitResetAt, a.TempUnschedulableUntil, a.OverloadUntil} {
		if until != nil && now.Before(*until) {
			return nil, recoveryConflict()
		}
	}
	shadows, err := s.accountRepo.ListShadowsByParent(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	if len(shadows) != 0 {
		return nil, recoveryConflict()
	}
	client := dbent.TxFromContext(ctx).Client()
	if _, err = client.ExecContext(ctx, `SELECT g.id FROM groups g JOIN account_groups ag ON ag.group_id=g.id
        WHERE ag.account_id=$1 ORDER BY g.id FOR SHARE OF g`, a.ID); err != nil {
		return nil, err
	}
	if err := lockRecoveryGrant(ctx); err != nil {
		return nil, err
	}
	rows, err := client.QueryContext(ctx, `SELECT r.failed_nonce::text,r.failed_generation,r.revision::text,r.accepted_nonce::text
        FROM codex_auth_recoveries r
        JOIN codex_auth_observation_ids f ON f.nonce=r.failed_nonce
        JOIN codex_auth_observation_ids v ON v.nonce=r.accepted_nonce
        WHERE r.account_id=$1 AND r.scope_hash=$2 AND r.rotated_at IS NOT NULL
        AND f.account_id=r.account_id AND f.scope_hash=r.scope_hash AND f.generation=r.failed_generation
        AND f.outcome='upstream_unauthorized' AND f.observed_at=r.failed_at AND f.consumed_revision IS NULL
        AND v.account_id=r.account_id AND v.scope_hash=r.scope_hash AND v.generation=$3
        AND v.outcome='upstream_accepted' AND v.observed_at=r.accepted_at AND v.consumed_revision IS NULL
        AND f.attempted_revision < v.attempted_revision AND v.attempted_revision < r.revision
        AND r.accepted_at BETWEEN clock_timestamp()-interval '60 seconds' AND clock_timestamp()+interval '5 seconds'
        AND NOT EXISTS(SELECT 1 FROM account_groups ag LEFT JOIN groups g ON g.id=ag.group_id
            WHERE ag.account_id=$1 AND (g.id IS NULL OR g.deleted_at IS NOT NULL OR g.platform<>'openai' OR g.status<>'active'))
        FOR UPDATE OF r,f,v`, a.ID, scope, CodexPoolGeneration(a))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, recoveryConflict()
	}
	p := &CodexAuthProof{ContractVersion: 1, Cause: "upstream_unauthorized", AccountID: a.ID, CurrentGeneration: CodexPoolGeneration(a)}
	var accepted string
	if err = rows.Scan(&p.FailedObservationID, &p.FailedGeneration, &p.Revision, &accepted); err != nil {
		return nil, err
	}
	if !recoveryNonce(accepted) || !recoveryNonce(p.FailedObservationID) || p.CurrentGeneration == p.FailedGeneration {
		return nil, recoveryConflict()
	}
	return p, nil
}

func (s *adminServiceImpl) CodexAuthRecoveryProof(ctx context.Context, snapshot *Account) *CodexAuthProof {
	if recoveryScope(ctx, snapshot) == "" {
		return nil
	}
	var proof *CodexAuthProof
	_, err := s.scopedAdminAccountTransaction(ctx, snapshot.ID, false, false, func(ctx context.Context) (*Account, error) {
		a, err := s.accountRepo.GetByID(ctx, snapshot.ID)
		if err != nil {
			return nil, err
		}
		if !a.UpdatedAt.Equal(snapshot.UpdatedAt) || CodexPoolGeneration(a) != CodexPoolGeneration(snapshot) ||
			recoveryScope(ctx, a) != recoveryScope(ctx, snapshot) ||
			!slices.Equal(sortedPoolGroups(a.GroupIDs), sortedPoolGroups(snapshot.GroupIDs)) {
			return nil, recoveryConflict()
		}
		proof, err = s.lockedAuthProof(ctx, a)
		return a, err
	})
	if err != nil {
		return nil
	}
	return proof
}

func (s *adminServiceImpl) RecoverCodexAuthError(ctx context.Context, id int64, cmd CodexAuthCommand) (*CodexAuthReceipt, error) {
	principal := adminaccess.RestrictedFromContext(ctx)
	if principal == nil || !cmd.Valid(id) {
		return nil, infraerrors.Forbidden("CODEX_RECOVERY_DENIED", "恢复操作未授权")
	}
	var receipt *CodexAuthReceipt
	_, err := s.scopedAdminAccountTransaction(ctx, id, false, true, func(ctx context.Context) (*Account, error) {
		a, err := s.accountRepo.GetByID(ctx, id)
		if err != nil && infraerrors.Code(err) != http.StatusNotFound {
			return nil, err
		}
		if a == nil || !principal.Policy.AllowsAccount(codexRecoveryPermission, scopedAccountResource(a)) {
			return nil, infraerrors.NotFound("CODEX_RECOVERY_NOT_FOUND", "账户不存在")
		}
		p, err := s.lockedAuthProof(ctx, a)
		if err != nil {
			return nil, err
		}
		if *p != cmd.CodexAuthProof || !slices.Equal(sortedPoolGroups(a.GroupIDs), sortedPoolGroups(cmd.Groups)) {
			return nil, recoveryConflict()
		}
		client := dbent.TxFromContext(ctx).Client()
		// The trigger consumes the proof. Keep all independent state, including
		// expired timestamps, model restrictions and policy, exactly as stored.
		rows, err := client.QueryContext(ctx, `UPDATE accounts a SET status='active',schedulable=true,error_message='',
            updated_at=clock_timestamp() FROM codex_auth_recoveries r
            WHERE a.id=$1 AND r.account_id=a.id AND r.revision=$2 AND a.deleted_at IS NULL
            AND a.status='error' AND NOT a.schedulable
            AND r.accepted_at BETWEEN clock_timestamp()-interval '60 seconds' AND clock_timestamp()+interval '5 seconds'
            AND (a.expires_at IS NULL OR a.expires_at>clock_timestamp())
            RETURNING nextval('codex_auth_revision_seq')::text,r.accepted_nonce::text`, id, p.Revision)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		if !rows.Next() {
			return nil, recoveryConflict()
		}
		receipt = &CodexAuthReceipt{ContractVersion: 1, AccountID: id, PreviousRevision: p.Revision, Status: StatusActive, Schedulable: true}
		var accepted string
		if err = rows.Scan(&receipt.Revision, &accepted); err != nil {
			return nil, err
		}
		if err = rows.Close(); err != nil {
			return nil, err
		}
		res, err := client.ExecContext(ctx, `UPDATE codex_auth_observation_ids SET consumed_revision=$1
            WHERE account_id=$2 AND nonce IN ($3,$4) AND consumed_revision IS NULL`, receipt.Revision, id, p.FailedObservationID, accepted)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 2 {
			return nil, recoveryConflict()
		}
		if _, err = client.ExecContext(ctx, `INSERT INTO scheduler_outbox(event_type,account_id) VALUES($1,$2)`, SchedulerOutboxEventAccountChanged, id); err != nil {
			return nil, err
		}
		after, err := s.accountRepo.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if !after.IsSchedulable() || after.ErrorMessage != "" || CodexPoolGeneration(after) != p.CurrentGeneration ||
			!slices.Equal(sortedPoolGroups(after.GroupIDs), sortedPoolGroups(cmd.Groups)) {
			return nil, recoveryConflict()
		}
		return after, nil
	})
	if err != nil {
		return nil, err
	}
	s.invalidateOpenAIVideoOptInCache()
	return receipt, nil
}
