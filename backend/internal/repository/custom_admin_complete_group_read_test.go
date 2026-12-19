//go:build unit

package repository

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"entgo.io/ent"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func completeReadContext(t *testing.T) context.Context {
	t.Helper()
	p := adminaccess.Policy{RequireCompleteGroupRead: true, Rules: []adminaccess.Rule{
		{Permissions: []string{"accounts.read"}, GroupIDs: []int64{1, 2}, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}},
		{Permissions: []string{"accounts.identity.read", "accounts.usage.read", "accounts.credentials", "accounts.stats.read"}, GroupIDs: []int64{1}, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}},
	}}
	require.NoError(t, adminaccess.ValidatePolicy(p))
	return adminaccess.WithPrincipal(context.Background(), &adminaccess.Principal{Policy: p})
}

func TestCompleteGroupReadPostgresListScope(t *testing.T) {
	client, db := scopedPermissionsTestDB(t)
	_, err := db.Exec(`INSERT INTO accounts(id) VALUES (4),(5),(6);
	INSERT INTO account_groups(account_id,group_id) VALUES (5,1),(5,2),(6,1);
	UPDATE accounts SET extra='{"email":"inside@example.test","codex_7d_used_percent":54}' WHERE id=5`)
	require.NoError(t, err)
	repo := newAccountRepositoryWithSQL(client, db, nil)
	ctx := completeReadContext(t)
	for _, tc := range []struct {
		page      int
		group     int64
		search    string
		total, id int64
	}{
		{1, 0, "", 3, 2}, {2, 0, "", 3, 5}, {3, 0, "", 3, 6}, {4, 0, "", 3, 0},
		{1, 1, "", 2, 5}, {1, 2, "", 2, 2}, {1, 9, "", 0, 0},
		{1, 1, "test@example.com", 0, 0}, {1, 0, "test@example.com", 0, 0},
		{1, 2, "inside@example.test", 1, 5},
	} {
		rows, total, err := repo.ScopedAdminList(ctx, pagination.PaginationParams{Page: tc.page, PageSize: 1}, "", "", "", tc.search, tc.group)
		require.NoError(t, err)
		require.Equal(t, tc.total, total, "%+v", tc)
		if tc.id == 0 {
			require.Empty(t, rows)
			continue
		}
		require.Len(t, rows, 1)
		require.Equal(t, tc.id, rows[0].ID)
		if tc.id == 5 {
			require.ElementsMatch(t, []int64{1, 2}, rows[0].GroupIDs)
			require.Equal(t, "inside@example.test", rows[0].Extra["email"])
			require.Equal(t, float64(54), rows[0].Extra["codex_7d_used_percent"])
		} else if tc.id == 2 {
			require.Empty(t, rows[0].Extra)
		}
	}
	candidates, err := repo.ScopedAdminCodexCandidates(ctx, service.ScopedCodexIdentity{Email: "test@example.com"})
	require.NoError(t, err)
	require.Empty(t, candidates)
	adminaccess.FromContext(ctx).Policy.RequireCompleteGroupRead = false
	rows, total, err := repo.ScopedAdminList(ctx, pagination.PaginationParams{Page: 1, PageSize: 1}, "", "", "", "", 1)
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	require.Len(t, rows, 1)
	require.EqualValues(t, 1, rows[0].ID)
}

func TestCompleteGroupReadPostgresListRepeatableRead(t *testing.T) {
	client, db := scopedPermissionsTestDB(t)
	_, err := db.Exec(`UPDATE accounts SET name='before', credentials='{"email":"before@example.test"}',
	extra='{"codex_7d_used_percent":42}' WHERE id=2;
	INSERT INTO account_groups(account_id,group_id) VALUES (2,1)`)
	require.NoError(t, err)
	// Commit on another connection between Count and the page query.
	changed := false
	client.Account.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, q ent.Query) (ent.Value, error) {
			v, err := next.Query(ctx, q)
			if _, count := v.(int); !count || err != nil || changed {
				return v, err
			}
			tx := dbent.TxFromContext(ctx)
			require.NotNil(t, tx)
			settings, err := tx.QueryContext(ctx, `SELECT current_setting('transaction_isolation'), current_setting('transaction_read_only')`)
			require.NoError(t, err)
			require.True(t, settings.Next())
			var isolation, readOnly string
			require.NoError(t, settings.Scan(&isolation, &readOnly))
			require.NoError(t, settings.Close())
			require.Equal(t, "repeatable read", isolation)
			require.Equal(t, "on", readOnly)
			_, err = db.ExecContext(ctx, `UPDATE accounts SET name='after', credentials='{"email":"after@example.test"}',
				extra='{"codex_7d_used_percent":99}' WHERE id=2;
				INSERT INTO account_groups(account_id,group_id) VALUES (2,9)`)
			require.NoError(t, err)
			changed = true
			return v, nil
		})
	}))
	ctx := completeReadContext(t)
	repo := newAccountRepositoryWithSQL(client, db, nil)
	page := pagination.PaginationParams{Page: 1, PageSize: 1}
	rows, total, err := repo.ScopedAdminList(ctx, page, "", "", "", "", 1)
	require.NoError(t, err)
	require.True(t, changed)
	require.EqualValues(t, 1, total)
	require.Len(t, rows, 1)
	require.Equal(t, "before", rows[0].Name)
	require.ElementsMatch(t, []int64{1, 2}, rows[0].GroupIDs)
	require.Equal(t, "before@example.test", rows[0].Credentials["email"])
	require.Equal(t, float64(42), rows[0].Extra["codex_7d_used_percent"])
	rows, total, err = repo.ScopedAdminList(ctx, page, "", "", "", "", 1)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, rows)
}

func TestCompleteGroupReadPostgresEventsAndMetrics(t *testing.T) {
	client, db := scopedPermissionsTestDB(t)
	_, err := db.Exec(`ALTER TABLE accounts ADD COLUMN rate_limited_at timestamptz;
	INSERT INTO accounts(id) VALUES (4),(5);
	INSERT INTO account_groups(account_id,group_id) VALUES (5,1),(5,2)`)
	require.NoError(t, err)
	ctx := completeReadContext(t)
	opts := &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	events, err := client.BeginTx(ctx, opts)
	require.NoError(t, err)
	defer events.Rollback()
	metrics, err := db.BeginTx(ctx, opts)
	require.NoError(t, err)
	defer metrics.Rollback()
	for _, ids := range [][]int64{{5}, {5, 1}, {5, 2}, {5, 3}, {5, 4}} {
		e, ee := authorizePoolEvents(ctx, events, ids)
		m, me := loadPoolMetricAccounts(ctx, metrics, ids)
		if len(ids) == 1 {
			require.NoError(t, ee)
			require.NoError(t, me)
			require.Len(t, e, 1)
			require.Len(t, m, 1)
			continue
		}
		require.ErrorIs(t, ee, service.ErrPoolEventsHidden)
		require.ErrorIs(t, me, service.ErrPoolMetricsHidden)
		require.Nil(t, e)
		require.Nil(t, m)
	}
}

func TestCompleteGroupReadPostgresPolicyCAS(t *testing.T) {
	repo := NewScopedAdminKeyRepository(scopedAdminKeyTestDB(t))
	ctx := completeReadContext(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	k := &service.ScopedAdminKey{ID: "scope-test", CreatedBy: 9, CreatedAt: now, UpdatedAt: now,
		ScopedAdminKeyInput: service.ScopedAdminKeyInput{Name: "scope", Enabled: true, AllowedIPs: []string{}, Policy: adminaccess.FromContext(ctx).Policy}}
	require.NoError(t, repo.InsertScopedAdminKey(ctx, k))
	k.ExpectedUpdatedAt = now
	k.UpdatedAt = now.Add(time.Second)
	k.Policy.RequireCompleteGroupRead = false
	require.ErrorIs(t, repo.UpdateScopedAdminKey(ctx, k), service.ErrScopedAdminKeyConflict)
	k.Policy.RequireCompleteGroupRead = true
	k.Enabled = false
	require.NoError(t, repo.UpdateScopedAdminKey(ctx, k))
	k.Enabled = true
	require.ErrorIs(t, repo.UpdateScopedAdminKey(ctx, k), service.ErrScopedAdminKeyConflict)
	saved, err := repo.GetScopedAdminKey(ctx, k.ID)
	require.NoError(t, err)
	require.True(t, saved.Policy.RequireCompleteGroupRead)
	require.False(t, saved.Enabled)
}

func TestCompleteGroupReadPostgresSnapshotWrite(t *testing.T) {
	client, db := scopedPermissionsTestDB(t)
	_, err := db.Exec(`ALTER TABLE accounts ADD COLUMN updated_at timestamptz;
	INSERT INTO accounts(id) VALUES (4),(5);
	INSERT INTO account_groups(account_id,group_id) VALUES (5,1),(5,2)`)
	require.NoError(t, err)
	repo := newAccountRepositoryWithSQL(client, db, nil)
	ctx := completeReadContext(t)
	update := map[string]any{"codex_usage_updated_at": "before"}
	for _, id := range []int64{1, 2, 4} {
		require.ErrorIs(t, repo.UpdateExtra(ctx, id, update), service.ErrAccountNotFound)
	}
	require.ErrorIs(t, repo.UpdateExtra(ctx, 5, map[string]any{service.UpstreamModelMetadataExtraKey: map[string]any{}}), service.ErrAccountNotFound)
	require.NoError(t, repo.UpdateExtra(ctx, 5, update))
	_, err = db.Exec(`INSERT INTO account_groups(account_id,group_id) VALUES (5,9)`)
	require.NoError(t, err)
	require.ErrorIs(t, repo.UpdateExtra(ctx, 5, map[string]any{"codex_usage_updated_at": "after"}), service.ErrAccountNotFound)
	var saved string
	require.NoError(t, db.QueryRow(`SELECT extra->>'codex_usage_updated_at' FROM accounts WHERE id=5`).Scan(&saved))
	require.Equal(t, "before", saved)
}
