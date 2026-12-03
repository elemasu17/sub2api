//go:build unit

package repository

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type codexTestUser struct {
	service.UserRepository
	password string
}

func (u *codexTestUser) GetByID(_ context.Context, id int64) (*service.User, error) {
	return &service.User{ID: id, Status: service.StatusActive, PasswordHash: u.password}, nil
}

type codexTestGroup struct {
	service.GroupRepository
	name      string
	exclusive bool
}

func (g *codexTestGroup) GetByIDLite(_ context.Context, id int64) (*service.Group, error) {
	return &service.Group{ID: id, Name: g.name, Status: "active", IsExclusive: g.exclusive}, nil
}
func (g *codexTestGroup) GetByID(ctx context.Context, id int64) (*service.Group, error) {
	return g.GetByIDLite(ctx, id)
}

func TestCodexDevicePostgresLifecycle(t *testing.T) {
	client, db := scopedPermissionsTestDB(t)
	ctx := context.Background()
	_, err := db.Exec(`CREATE TABLE users(id BIGINT PRIMARY KEY); INSERT INTO users VALUES (1),(2);
	CREATE TABLE api_keys(id BIGSERIAL PRIMARY KEY, user_id BIGINT, group_id BIGINT, name TEXT, key TEXT UNIQUE, status TEXT, expires_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ, updated_at TIMESTAMPTZ, deleted_at TIMESTAMPTZ, quota NUMERIC, quota_used NUMERIC, rate_limit_5h NUMERIC,
	rate_limit_1d NUMERIC,rate_limit_7d NUMERIC, usage_5h NUMERIC, usage_1d NUMERIC, usage_7d NUMERIC)`)
	require.NoError(t, err)
	migration, err := os.ReadFile("../../migrations/253_codex_device_sessions.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)
	user, group := &codexTestUser{}, &codexTestGroup{name: "特惠010"}
	s := service.CodexDeviceService{DB: client, Keys: service.NewAPIKeyService(NewAPIKeyRepository(client, db), user, group, nil, nil, nil, &config.Config{})}
	begin := func() service.CodexDeviceStart { t.Helper(); v, err := s.Start(ctx); require.NoError(t, err); return v }
	d := begin()
	binding := strings.Repeat("a", 64)
	require.NoError(t, service.ValidateCodexMailSession(ctx, client, d.UserCode, binding))
	require.Error(t, service.ValidateCodexMailSession(ctx, client, d.UserCode, "invalid"))
	pending, err := s.Exchange(ctx, d.DeviceCode, false)
	require.NoError(t, err)
	require.Equal(t, "pending", pending.Status)
	require.Empty(t, pending.APIKey)
	group.exclusive = true
	require.Equal(t, 403, infraerrors.Code(s.Approve(ctx, d.UserCode, 1)))
	group.exclusive = false
	group.name = "replacement"
	require.Equal(t, 403, infraerrors.Code(s.Approve(ctx, d.UserCode, 1)))
	group.name = "特惠010"
	require.NoError(t, s.Approve(ctx, d.UserCode, 1))
	require.NoError(t, s.Approve(ctx, d.UserCode, 1))
	require.Equal(t, 409, infraerrors.Code(s.Approve(ctx, d.UserCode, 2)))
	require.Error(t, service.ValidateCodexMailSession(ctx, client, d.UserCode, binding))
	_, err = s.Exchange(ctx, d.UserCode, false)
	require.Equal(t, 410, infraerrors.Code(err))
	user.password = "changed"
	_, err = s.Exchange(ctx, d.DeviceCode, false)
	require.Equal(t, 410, infraerrors.Code(err))
	user.password = ""
	// A failure after the key INSERT must roll back both tables.
	_, err = db.Exec("ALTER TABLE codex_device_sessions ADD CONSTRAINT force_failure CHECK(api_key_id IS NULL)")
	require.NoError(t, err)
	_, err = s.Exchange(ctx, d.DeviceCode, false)
	require.Error(t, err)
	var count int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM api_keys").Scan(&count))
	require.Zero(t, count)
	_, err = db.Exec("ALTER TABLE codex_device_sessions DROP CONSTRAINT force_failure")
	require.NoError(t, err)
	const n = 8
	var results [n]service.CodexDeviceResult
	var errs [n]error
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() { defer wg.Done(); results[i], errs[i] = s.Exchange(ctx, d.DeviceCode, false) }()
	}
	wg.Wait()
	for i := range n {
		require.NoError(t, errs[i])
		require.NotEmpty(t, results[i].APIKey)
		require.True(t, results[i].APIKey == results[0].APIKey)
		require.EqualValues(t, 9, results[i].GroupID)
	}
	var expiry sql.NullTime
	require.NoError(t, db.QueryRow("SELECT expires_at FROM api_keys").Scan(&expiry))
	require.True(t, expiry.Valid)
	for range 2 {
		r, err := s.Exchange(ctx, d.DeviceCode, true)
		require.NoError(t, err)
		require.Equal(t, "active", r.Status)
		require.Empty(t, r.APIKey)
	}
	require.NoError(t, db.QueryRow("SELECT expires_at FROM api_keys").Scan(&expiry))
	require.False(t, expiry.Valid)
	_, err = s.Exchange(ctx, d.DeviceCode, false)
	require.Equal(t, 409, infraerrors.Code(err))
	unclaimed := begin()
	require.NoError(t, s.Approve(ctx, unclaimed.UserCode, 1))
	_, err = s.Exchange(ctx, unclaimed.DeviceCode, false)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE codex_device_sessions SET expires_at=now()-interval '1 second' WHERE NOT acknowledged;
	UPDATE api_keys SET expires_at=now()-interval '1 second' WHERE expires_at IS NOT NULL`)
	require.NoError(t, err)
	_, err = s.Exchange(ctx, unclaimed.DeviceCode, true)
	require.Equal(t, 410, infraerrors.Code(err))
	begin()
	require.NoError(t, db.QueryRow("SELECT count(*) FROM api_keys WHERE deleted_at IS NULL").Scan(&count))
	require.Equal(t, 1, count)
}
