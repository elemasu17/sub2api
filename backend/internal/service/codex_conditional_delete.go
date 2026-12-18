package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type CodexDeleteCondition struct {
	ContractVersion     int    `json:"contract_version"`
	AccountID           int64  `json:"account_id"`
	ExpectedGeneration  string `json:"expected_credential_generation"`
	ExpectedRevision    string `json:"expected_revision"`
	ExpectedSchedulable *bool  `json:"expected_schedulable"`
}

var codexDeleteDigest = regexp.MustCompile("^[a-f0-9]{64}$")

func (c CodexDeleteCondition) Valid(id int64) bool {
	return id > 0 && c.AccountID == id && c.ContractVersion == 1 &&
		c.ExpectedSchedulable != nil && !*c.ExpectedSchedulable &&
		codexDeleteDigest.MatchString(c.ExpectedGeneration) && codexDeleteDigest.MatchString(c.ExpectedRevision)
}

func codexDeleteAllowed(a *Account, p adminaccess.Policy) bool {
	r := scopedAccountResource(a)
	for _, permission := range []string{"accounts.read", "accounts.identity.read", "openai.quota.read", "accounts.delete"} {
		if !p.AllowsAccount(permission, r) {
			return false
		}
	}
	for _, g := range r.GroupIDs {
		if !p.AllowsGroup("accounts.read", r, g) {
			return false
		}
	}
	return true
}

// CodexDeletePrecondition binds the scoped detail to the account row version
// and group membership (group changes need not update accounts.updated_at).
func CodexDeletePrecondition(a *Account, p adminaccess.Policy) *CodexDeleteCondition {
	if a == nil || !codexDeleteAllowed(a, p) {
		return nil
	}
	return closedCodexCondition(a)
}

func closedCodexCondition(a *Account) *CodexDeleteCondition {
	if a.ID <= 0 || a.Schedulable || a.UpdatedAt.IsZero() {
		return nil
	}
	generation := CodexPoolGeneration(a)
	if generation == "" {
		return nil
	}
	raw, err := json.Marshal([]any{a.ID, generation, a.UpdatedAt.UTC(), a.GetChatGPTUserID(), a.Status, a.Schedulable, sortedPoolGroups(a.GroupIDs)})
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(raw)
	return &CodexDeleteCondition{ContractVersion: 1, AccountID: a.ID, ExpectedGeneration: generation,
		ExpectedRevision: hex.EncodeToString(sum[:]), ExpectedSchedulable: new(bool)}
}

type CodexDeleteReceipt struct {
	ContractVersion     int    `json:"contract_version"`
	AccountID           int64  `json:"account_id"`
	Generation          string `json:"credential_generation"`
	PreviousRevision    string `json:"previous_revision"`
	PreviousSchedulable bool   `json:"previous_schedulable"`
	Deleted             bool   `json:"deleted"`
}

func (s *adminServiceImpl) DeleteCodexIfClosed(ctx context.Context, id int64, cmd CodexDeleteCondition) (*CodexDeleteReceipt, error) {
	principal := adminaccess.RestrictedFromContext(ctx)
	if principal == nil || principal.KeyID == "" || !cmd.Valid(id) {
		return nil, infraerrors.Forbidden("SCOPED_ACCOUNT_FORBIDDEN", "操作未授权")
	}
	var receipt CodexDeleteReceipt
	// ScopedAdminWrite owns both row locks, reauthorization, shadow checks,
	// rollback and scheduler cache invalidation after commit.
	_, err := s.ScopedAdminWrite(ctx, id, "accounts.delete", nil, func(txctx context.Context, a *Account) (*Account, error) {
		if !codexDeleteAllowed(a, principal.Policy) {
			return nil, infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账户不存在")
		}
		current := closedCodexCondition(a)
		if current == nil || current.AccountID != id || current.ExpectedGeneration != cmd.ExpectedGeneration || current.ExpectedRevision != cmd.ExpectedRevision {
			return nil, infraerrors.Conflict("CODEX_DELETE_CONFLICT", "账户状态已变更")
		}
		// Delete only the locked ID. Never cascade to an unconfirmed shadow.
		if err := s.accountRepo.Delete(txctx, id); err != nil {
			return nil, err
		}
		live, err := dbent.TxFromContext(txctx).Client().Account.Query().Where(dbaccount.IDEQ(id), dbaccount.DeletedAtIsNil()).Exist(txctx)
		if err != nil {
			return nil, err
		}
		if live {
			return nil, infraerrors.Conflict("CODEX_DELETE_UNCONFIRMED", "删除未确认")
		}
		receipt = CodexDeleteReceipt{ContractVersion: 1, AccountID: a.ID, Generation: current.ExpectedGeneration,
			PreviousRevision: current.ExpectedRevision, PreviousSchedulable: a.Schedulable, Deleted: true}
		return a, nil
	})
	if err != nil {
		return nil, err
	}
	s.invalidateOpenAIVideoOptInCache()
	return &receipt, nil
}
