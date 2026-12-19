package service

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type scopedAccountOperationKey struct{}

// WithScopedAdminAccountOperation 仅供已完成动作验权的处理器传递同一操作的后续查询。
// 例如重置后的额度刷新仍属于重置操作，不要求额外授予读取权限。
func WithScopedAdminAccountOperation(ctx context.Context, action string) context.Context {
	return context.WithValue(ctx, scopedAccountOperationKey{}, action)
}
func scopedAccountOperation(ctx context.Context, fallback string) string {
	if action, ok := ctx.Value(scopedAccountOperationKey{}).(string); ok && action != "" {
		return action
	}
	return fallback
}

func scopedAccountAccess(ctx context.Context, repo AccountRepository, a *Account, action string, parent bool) error {
	p := adminaccess.RestrictedFromContext(ctx)
	if p == nil {
		return nil
	}
	denied := func() error { return infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账户不存在") }
	if a == nil || !p.Policy.AllowsAccount(action, scopedAccountResource(a)) {
		return denied()
	}
	if parent && a.IsShadow() {
		if repo == nil || a.ParentAccountID == nil || *a.ParentAccountID == a.ID {
			return denied()
		}
		source, err := repo.GetByID(ctx, *a.ParentAccountID)
		if err != nil || source == nil || source.IsShadow() || !p.Policy.AllowsAccount(action, scopedAccountResource(source)) {
			return denied()
		}
	}
	return nil
}
func scopedAccountIDAccess(ctx context.Context, repo AccountRepository, id int64, action string, parent bool) error {
	if adminaccess.RestrictedFromContext(ctx) == nil {
		return nil
	}
	if repo == nil {
		return infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账户不存在")
	}
	a, err := repo.GetByID(ctx, id)
	if err != nil {
		return infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账户不存在")
	}
	return scopedAccountAccess(ctx, repo, a, action, parent)
}

// CanWriteScopedAccountSnapshot rechecks the original action after an upstream
// read. Only server-generated metadata reaches UpdateExtra, never user patches.
func CanWriteScopedAccountSnapshot(ctx context.Context, a adminaccess.Account, updates map[string]any) bool {
	p := adminaccess.RestrictedFromContext(ctx)
	if p == nil || !p.Policy.RequireCompleteGroupRead {
		return true
	}
	if !p.Policy.AllowsAccount("accounts.read", a) {
		return false
	}
	if _, models := updates[UpstreamModelMetadataExtraKey]; models && !p.Policy.AllowsAccount("accounts.models.write", a) {
		return false
	}
	if _, referral := updates[openAIReferralSnapshotKey]; referral && !p.Policy.AllowsAccount(scopedAccountOperation(ctx, "openai.referrals.read"), a) {
		return false
	}
	_, credits := updates[openaiQuotaCreditsKey]
	_, reset := updates[openaiQuotaResetCreditsKey]
	if credits || reset {
		return p.Policy.AllowsAccount(scopedAccountOperation(ctx, "openai.quota.read"), a)
	}
	if _, usage := updates["codex_usage_updated_at"]; usage {
		return p.Policy.AllowsAccount("accounts.usage.read", a)
	}
	return true
}
