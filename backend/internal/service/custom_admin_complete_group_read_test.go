//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func completeReadTestPolicy() adminaccess.Policy {
	return adminaccess.Policy{RequireCompleteGroupRead: true, Rules: []adminaccess.Rule{
		{Permissions: []string{"accounts.read"}, GroupIDs: []int64{1, 2, 3}, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}},
		{Permissions: []string{"accounts.update", "accounts.status", "accounts.groups", "accounts.stats.read", "accounts.identity.read", "openai.quota.read"}, GroupIDs: []int64{1, 3}, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}},
	}}
}

func TestCompleteGroupReadLegacyUpdate(t *testing.T) {
	ctx := context.Background()
	in := ScopedAdminKeyInput{Name: "strict", Enabled: true, AllowedIPs: []string{"192.0.2.1"}, Policy: completeReadTestPolicy()}
	repo := &scopedKeyMemoryRepo{item: &ScopedAdminKey{ID: "test", ScopedAdminKeyInput: in}}
	settings := &SettingService{scopedAdminKeyRepo: repo}
	legacy := ScopedAdminKeyInput{Name: "legacy", Enabled: true}
	_, err := settings.UpdateScopedAdminKey(ctx, "test", legacy)
	require.Equal(t, 400, infraerrors.Code(err))
	require.Equal(t, in, repo.item.ScopedAdminKeyInput)
	legacy.Enabled = false
	disabled, err := settings.UpdateScopedAdminKey(ctx, "test", legacy)
	require.NoError(t, err)
	expected := in
	expected.Enabled = false
	require.Equal(t, expected, disabled.ScopedAdminKeyInput)
	legacy.Enabled = true
	_, err = settings.UpdateScopedAdminKey(ctx, "test", legacy)
	require.Equal(t, 400, infraerrors.Code(err))
	_, err = settings.UpdateScopedAdminKey(ctx, "test", in)
	require.NoError(t, err)
	require.True(t, repo.item.Enabled)
	require.NoError(t, settings.RevokeScopedAdminKey(ctx, "test"))
	require.NotNil(t, repo.item.RevokedAt)
}

func TestCompleteGroupReadPostgresLockedWrite(t *testing.T) {
	login, db := scopedAdminAccountTestDB(t)
	_, err := db.Exec(`CREATE TABLE account_groups(account_id BIGINT,group_id BIGINT);
	INSERT INTO accounts(id) VALUES (1),(2),(3),(4);
	INSERT INTO account_groups VALUES (1,1),(1,2),(2,2),(3,1)`)
	require.NoError(t, err)
	repo := &scopedAdminWriteTestRepo{login: login}
	admin := &adminServiceImpl{accountRepo: repo, groupRepo: &scopedAdminWriteTestGroups{}, entClient: dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))}
	p := completeReadTestPolicy()
	require.NoError(t, adminaccess.ValidatePolicy(p))
	ctx := adminaccess.WithPrincipal(context.Background(), &adminaccess.Principal{Policy: p})
	write := func(id int64, body string) error {
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(body), &fields))
		_, err := admin.ScopedAdminWrite(ctx, id, "", fields, nil)
		return err
	}
	a, err := admin.GetAccount(ctx, 1)
	require.NoError(t, err)
	require.True(t, CanReadPoolGeneration(ctx, scopedAccountResource(a)))
	require.NoError(t, write(1, `{"name":"inside","group_ids":[3]}`))
	a, err = admin.GetAccount(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, []int64{2, 3}, a.GroupIDs)
	require.Equal(t, "inside", a.Name)
	require.Equal(t, 403, infraerrors.Code(write(1, `{"group_ids":[2]}`)))
	require.Equal(t, 403, infraerrors.Code(write(1, `{"group_ids":[9]}`)))
	require.Equal(t, 403, infraerrors.Code(write(2, `{"schedulable":true}`)))
	require.Equal(t, 403, infraerrors.Code(write(3, `{"group_ids":[]}`)))
	run := func(txctx context.Context, a *Account) (*Account, error) {
		require.NotNil(t, dbent.TxFromContext(txctx))
		require.Equal(t, []int64{2, 3}, a.GroupIDs)
		return a, nil
	}
	_, err = admin.ScopedAdminWrite(ctx, 1, "accounts.status", nil, run)
	require.NoError(t, err)
	// A successful preflight cannot be reused after a membership change.
	_, err = db.Exec(`INSERT INTO account_groups VALUES (1,9)`)
	require.NoError(t, err)
	for _, id := range []int64{1, 4} {
		_, err = admin.GetAccount(ctx, id)
		require.Equal(t, 404, infraerrors.Code(err))
		for _, body := range []string{`{"name":"outside"}`, `{"schedulable":true}`, `{"status":"active"}`, `{"group_ids":[1]}`} {
			require.Equal(t, 404, infraerrors.Code(write(id, body)), body)
		}
		_, err = admin.ScopedAdminWrite(ctx, id, "accounts.status", nil, run)
		require.Equal(t, 404, infraerrors.Code(err))
	}
	a, err = repo.GetByID(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, "inside", a.Name)
	require.Equal(t, []int64{2, 3, 9}, a.GroupIDs)
	require.False(t, CanReadPoolGeneration(ctx, scopedAccountResource(a)))
	require.False(t, CanReadPoolEvents(ctx, scopedAccountResource(a)))
}

func TestCompleteGroupReadBatchDetails(t *testing.T) {
	repo := &scopedStatisticsBatchRepo{stubQuotaAccountRepo: stubQuotaAccountRepo{accounts: map[int64]*Account{
		1: {ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, GroupIDs: []int64{1, 2}},
		2: {ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, GroupIDs: []int64{1, 9}},
	}}}
	admin := &adminServiceImpl{accountRepo: repo}
	ctx := adminaccess.WithPrincipal(context.Background(), &adminaccess.Principal{Policy: completeReadTestPolicy()})
	rows, err := admin.GetAccountsByIDs(ctx, []int64{1})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	rows, err = admin.GetAccountsByIDs(ctx, []int64{1, 2})
	require.Equal(t, 404, infraerrors.Code(err))
	require.Nil(t, rows)
}
