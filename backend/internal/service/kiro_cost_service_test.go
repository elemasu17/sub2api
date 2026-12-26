//go:build unit

package service

import (
	"context"
	"errors"
	"math"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestKiroCostConfigDefaultsAndRoundTrip(t *testing.T) {
	repo := newMockSettingRepo()
	repo.data[SettingBalanceRechargeMult] = "7.2"
	svc := NewKiroCostService(repo, nil)

	view, err := svc.GetConfig(context.Background())
	require.NoError(t, err)
	require.InDelta(t, 0.3, view.Config.Margin, 1e-9)
	require.Equal(t, 30, view.Config.WindowDays)
	require.NotNil(t, view.Config.Accounts)
	require.InDelta(t, 7.2, view.BalanceRechargeMultiplier, 1e-9)

	total := 10780.0
	unit := 0.15
	cfg := &KiroCostConfig{Margin: 0.25, WindowDays: 7, BalanceUnitPrice: &unit,
		Accounts: map[string]KiroCostAccountInput{"3": {PurchaseCost: 140, TotalCredits: &total}}}
	require.NoError(t, svc.SaveConfig(context.Background(), cfg))

	view, err = svc.GetConfig(context.Background())
	require.NoError(t, err)
	require.InDelta(t, 0.25, view.Config.Margin, 1e-9)
	require.Equal(t, 7, view.Config.WindowDays)
	require.InDelta(t, 140, view.Config.Accounts["3"].PurchaseCost, 1e-9)
	require.InDelta(t, 10780, *view.Config.Accounts["3"].TotalCredits, 1e-9)
	require.InDelta(t, 0.15, *view.Config.BalanceUnitPrice, 1e-9)
}

func TestKiroCostConfigValidation(t *testing.T) {
	neg := -1.0
	zero := 0.0
	cases := map[string]*KiroCostConfig{
		"margin too high":  {Margin: 0.99},
		"margin negative":  {Margin: -0.1},
		"margin NaN":       {Margin: math.NaN()},
		"unit price zero":  {BalanceUnitPrice: &zero},
		"window too long":  {WindowDays: 5000},
		"bad account key":  {Accounts: map[string]KiroCostAccountInput{"abc": {}}},
		"non-positive key": {Accounts: map[string]KiroCostAccountInput{"0": {}}},
		"negative cost":    {Accounts: map[string]KiroCostAccountInput{"1": {PurchaseCost: -5}}},
		"negative credits": {Accounts: map[string]KiroCostAccountInput{"1": {TotalCredits: &neg}}},
		"infinite cost":    {Accounts: map[string]KiroCostAccountInput{"1": {PurchaseCost: math.Inf(1)}}},
	}
	for name, cfg := range cases {
		err := ValidateKiroCostConfig(cfg)
		require.Error(t, err, name)
		require.True(t, errors.Is(err, ErrKiroCostInvalid), name)
	}
	require.NoError(t, ValidateKiroCostConfig(&KiroCostConfig{Margin: 0.95}))
}

func TestKiroCostSaveRejectsInvalidWithoutWriting(t *testing.T) {
	repo := newMockSettingRepo()
	svc := NewKiroCostService(repo, nil)
	require.Error(t, svc.SaveConfig(context.Background(), &KiroCostConfig{Margin: 2}))
	_, ok := repo.data[SettingKeyKiroCostConfig]
	require.False(t, ok)
}

func TestKiroCostStatsQueriesReadOnlyAndScans(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	rows := sqlmock.NewRows([]string{"account_id", "model", "requests", "credit", "matched_requests", "matched_credit", "standard_cost"}).
		AddRow(int64(3), "claude-opus-4.8", int64(115), 96.29, int64(115), 96.29, 11.01).
		AddRow(int64(3), "claude-sonnet-5", int64(70), 21.25, int64(68), 20.5, 1.68)
	mock.ExpectQuery(regexp.QuoteMeta("FROM kiro_usage_meters m")).WillReturnRows(rows)

	svc := NewKiroCostService(nil, db)
	stats, err := svc.Stats(context.Background(), 30)
	require.NoError(t, err)
	require.NotNil(t, stats.Since)
	require.Len(t, stats.Rows, 2)
	require.Equal(t, "claude-sonnet-5", stats.Rows[1].Model)
	require.EqualValues(t, 68, stats.Rows[1].MatchedRequests)
	require.InDelta(t, 1.68, stats.Rows[1].StandardCost, 1e-9)
	require.NoError(t, mock.ExpectationsWereMet())

	// 只读：SQL 里不能出现写操作。
	for _, kw := range []string{"INSERT", "UPDATE", "DELETE", "ALTER", "DROP"} {
		require.NotContains(t, kiroCostStatsSQL, kw)
	}
}

func TestKiroCostStatsAllTimeAndBounds(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	mock.ExpectQuery(regexp.QuoteMeta("FROM kiro_usage_meters m")).WithArgs(nil).
		WillReturnRows(sqlmock.NewRows([]string{"account_id", "model", "requests", "credit", "matched_requests", "matched_credit", "standard_cost"}))

	svc := NewKiroCostService(nil, db)
	stats, err := svc.Stats(context.Background(), 0)
	require.NoError(t, err)
	require.Nil(t, stats.Since)
	require.Empty(t, stats.Rows)
	require.NoError(t, mock.ExpectationsWereMet())

	_, err = svc.Stats(context.Background(), -1)
	require.True(t, errors.Is(err, ErrKiroCostInvalid))
}
