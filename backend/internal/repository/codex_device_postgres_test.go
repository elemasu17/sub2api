//go:build unit

package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"net/url"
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
	platform  string
	status    string
	exclusive bool
}

func (g *codexTestGroup) GetByIDLite(_ context.Context, id int64) (*service.Group, error) {
	name := g.name
	if name == "" {
		name = map[int64]string{9: "特惠010", 11: "稳定015", 12: "稳定020", 18: "正价Kiro-Claude"}[id]
	}
	return &service.Group{ID: id, Name: name, Platform: g.platform, Status: g.status, IsExclusive: g.exclusive}, nil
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
	_, err = db.Exec(`INSERT INTO codex_device_sessions(device_hash,user_code_hash,expires_at)
		VALUES ('legacy-device','legacy-user',now()+interval '1 minute')`)
	require.NoError(t, err)
	migration, err = os.ReadFile("../../migrations/254_codex_device_group_choice.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)
	var legacyGroup int64
	require.NoError(t, db.QueryRow("SELECT group_id FROM codex_device_sessions WHERE device_hash='legacy-device'").Scan(&legacyGroup))
	require.EqualValues(t, 9, legacyGroup)
	migration, err = os.ReadFile("../../migrations/255_codex_local_authorization.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO codex_device_sessions(device_hash,user_code_hash,expires_at,group_id) VALUES ('pre-claude','pre-claude',now(),18)")
	require.Error(t, err, "group 18 is rejected before migration 260")
	migration, err = os.ReadFile("../../migrations/260_codex_device_claude_group.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)
	var checks int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM pg_constraint WHERE conname IN
		('codex_device_sessions_group_id_check','codex_local_authorizations_group_id_check')
		AND connamespace = current_schema()::regnamespace`).Scan(&checks))
	require.Equal(t, 2, checks)
	user, group := &codexTestUser{}, &codexTestGroup{platform: "openai", status: "active"}
	s := service.CodexDeviceService{DB: client, Keys: service.NewAPIKeyService(NewAPIKeyRepository(client, db), user, group, nil, nil, nil, &config.Config{})}
	begin := func() service.CodexDeviceStart {
		t.Helper()
		v, err := s.Start(ctx, 9)
		require.NoError(t, err)
		return v
	}
	d := begin()
	binding := strings.Repeat("a", 64)
	require.NoError(t, service.ValidateCodexMailSession(ctx, client, d.UserCode, binding))
	require.Error(t, service.ValidateCodexMailSession(ctx, client, d.UserCode, "invalid"))
	pending, err := s.Exchange(ctx, d.DeviceCode, false)
	require.NoError(t, err)
	require.Equal(t, "pending", pending.Status)
	require.Empty(t, pending.APIKey)
	group.exclusive = true
	require.Equal(t, 403, infraerrors.Code(s.Approve(ctx, d.UserCode, 1, 9)))
	group.exclusive = false
	require.Equal(t, 409, infraerrors.Code(s.Approve(ctx, d.UserCode, 1, 12)))
	group.name = "replacement"
	require.Equal(t, 403, infraerrors.Code(s.Approve(ctx, d.UserCode, 1, 9)))
	group.name = ""
	require.NoError(t, s.Approve(ctx, d.UserCode, 1, 9))
	require.NoError(t, s.Approve(ctx, d.UserCode, 1, 9))
	require.Equal(t, 409, infraerrors.Code(s.Approve(ctx, d.UserCode, 2, 9)))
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
	require.NoError(t, s.Approve(ctx, unclaimed.UserCode, 1, 9))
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

	for _, id := range []int64{12, 11, 9, 18} {
		choice, err := s.Start(ctx, id)
		require.NoError(t, err)
		require.Equal(t, 409, infraerrors.Code(s.Approve(ctx, choice.UserCode, 1, 13)))
		// Codex groups run on OpenAI accounts; the Claude group 18 on Kiro.
		platform, wrong := "openai", "kiro"
		if id == 18 {
			platform, wrong = "kiro", "openai"
		}
		for _, bad := range []string{"anthropic", wrong} {
			group.platform = bad
			require.Equal(t, 403, infraerrors.Code(s.Approve(ctx, choice.UserCode, 1, id)))
		}
		group.platform = platform
		require.NoError(t, s.Approve(ctx, choice.UserCode, 1, id))
		require.NoError(t, s.Approve(ctx, choice.UserCode, 1, id))
		other := int64(11)
		if id == other {
			other = 12
		}
		require.Equal(t, 409, infraerrors.Code(s.Approve(ctx, choice.UserCode, 1, other)))
		group.status = "inactive"
		_, err = s.Exchange(ctx, choice.DeviceCode, false)
		require.Equal(t, 403, infraerrors.Code(err))
		group.status = "active"
		key, err := s.Exchange(ctx, choice.DeviceCode, false)
		require.NoError(t, err)
		require.Equal(t, id, key.GroupID)
		var stored int64
		var keyName string
		require.NoError(t, db.QueryRow("SELECT group_id, name FROM api_keys WHERE key=$1", key.APIKey).Scan(&stored, &keyName))
		require.Equal(t, id, stored)
		require.Equal(t, map[bool]string{true: "Claude Desktop", false: "Codex Desktop"}[id == 18], keyName)
		group.exclusive = true
		_, err = s.Exchange(ctx, choice.DeviceCode, true)
		require.Equal(t, 403, infraerrors.Code(err))
		group.exclusive = false
		_, err = s.Exchange(ctx, choice.DeviceCode, true)
		require.NoError(t, err)
	}
	group.platform = "openai"

	_, err = s.Start(ctx, 13)
	require.Equal(t, 400, infraerrors.Code(err))
	concurrent, err := s.Start(ctx, 12)
	require.NoError(t, err)
	type decision struct {
		group int64
		err   error
	}
	decisions := make(chan decision, 2)
	for _, id := range []int64{11, 12} {
		go func() { decisions <- decision{id, s.Approve(ctx, concurrent.UserCode, 1, id)} }()
	}
	a, b := <-decisions, <-decisions
	if a.err != nil {
		a, b = b, a
	}
	require.NoError(t, a.err)
	require.EqualValues(t, 12, a.group)
	require.Equal(t, 409, infraerrors.Code(b.err))
	winner, err := s.Exchange(ctx, concurrent.DeviceCode, false)
	require.NoError(t, err)
	require.Equal(t, a.group, winner.GroupID)
	t.Run("local browser code and PKCE exchange", func(t *testing.T) {
		verifier := strings.Repeat("A", 43)
		digest := sha256.Sum256([]byte(verifier))
		req := service.CodexLocalRequest{
			GroupID: 12, RedirectURI: "http://127.0.0.1:41888/codex/callback",
			State: strings.Repeat("A", 43), Method: "S256", Challenge: base64.RawURLEncoding.EncodeToString(digest[:]),
		}
		grant, err := s.StartLocal(ctx, req)
		require.NoError(t, err)
		require.NoError(t, service.ValidateCodexMailSession(ctx, client, grant.UserCode, binding))
		require.Error(t, s.Approve(ctx, grant.UserCode, 1, 12))
		_, err = s.ApproveLocal(ctx, d.UserCode, 1, 9)
		require.Error(t, err)
		_, err = s.ApproveLocal(ctx, grant.UserCode, 1, 11)
		require.Error(t, err)
		callback, err := s.ApproveLocal(ctx, grant.UserCode, 1, 12)
		require.NoError(t, err)
		_, err = s.ApproveLocal(ctx, grant.UserCode, 2, 12)
		require.Error(t, err)
		u, err := url.Parse(callback)
		require.NoError(t, err)
		code := u.Query().Get("code")
		require.Equal(t, req.State, u.Query().Get("state"))
		require.Equal(t, 2, len(u.Query()))
		u.RawQuery = ""
		require.Equal(t, req.RedirectURI, u.String())
		_, err = s.Exchange(ctx, code, false)
		require.Error(t, err)
		valid := service.CodexLocalExchangeRequest{Code: code, Verifier: verifier, RedirectURI: req.RedirectURI}
		for _, wrong := range []service.CodexLocalExchangeRequest{
			{Code: code, Verifier: strings.Repeat("B", 43), RedirectURI: req.RedirectURI},
			{Code: code, Verifier: verifier, RedirectURI: "http://127.0.0.1:41889/codex/callback"},
		} {
			_, err := s.ExchangeLocal(ctx, wrong)
			require.Error(t, err)
		}
		type exchangeResult struct {
			r   service.CodexLocalExchange
			err error
		}
		exchanges := make(chan exchangeResult, 2)
		for range 2 {
			go func() { r, err := s.ExchangeLocal(ctx, valid); exchanges <- exchangeResult{r, err} }()
		}
		first, second := <-exchanges, <-exchanges
		if first.err != nil {
			first, second = second, first
		}
		require.NoError(t, first.err)
		require.Error(t, second.err)
		require.EqualValues(t, 12, first.r.GroupID)
		result, err := s.Exchange(ctx, first.r.DeviceCode, false)
		require.NoError(t, err)
		require.EqualValues(t, 12, result.GroupID)
		ack, err := s.Exchange(ctx, first.r.DeviceCode, true)
		require.NoError(t, err)
		require.Equal(t, "active", ack.Status)
		expired, err := s.StartLocal(ctx, req)
		require.NoError(t, err)
		_, err = db.Exec("UPDATE codex_local_authorizations SET expires_at=now()-interval '1 minute'")
		require.NoError(t, err)
		_, err = s.ApproveLocal(ctx, expired.UserCode, 1, 12)
		require.Error(t, err)
	})
	t.Run("local browser code for the Claude group", func(t *testing.T) {
		verifier := strings.Repeat("C", 43)
		digest := sha256.Sum256([]byte(verifier))
		req := service.CodexLocalRequest{
			GroupID: 18, RedirectURI: "http://127.0.0.1:41888/codex/callback",
			State: strings.Repeat("C", 42) + "A", Method: "S256", Challenge: base64.RawURLEncoding.EncodeToString(digest[:]),
		}
		grant, err := s.StartLocal(ctx, req)
		require.NoError(t, err)
		require.NoError(t, service.ValidateCodexMailSession(ctx, client, grant.UserCode, binding))
		_, err = s.ApproveLocal(ctx, grant.UserCode, 1, 12)
		require.Error(t, err)
		_, err = s.ApproveLocal(ctx, grant.UserCode, 1, 18)
		require.Error(t, err, "group 18 must run on Kiro accounts")
		group.platform = "kiro"
		defer func() { group.platform = "openai" }()
		callback, err := s.ApproveLocal(ctx, grant.UserCode, 1, 18)
		require.NoError(t, err)
		u, err := url.Parse(callback)
		require.NoError(t, err)
		r, err := s.ExchangeLocal(ctx, service.CodexLocalExchangeRequest{Code: u.Query().Get("code"), Verifier: verifier, RedirectURI: req.RedirectURI})
		require.NoError(t, err)
		require.EqualValues(t, 18, r.GroupID)
		key, err := s.Exchange(ctx, r.DeviceCode, false)
		require.NoError(t, err)
		require.EqualValues(t, 18, key.GroupID)
	})
}
