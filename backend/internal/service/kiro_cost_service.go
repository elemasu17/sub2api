package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// SettingKeyKiroCostConfig 保存 Kiro 成本测算页的管理员输入（采购成本、
// 可用积分、毛利率等）。只用于辅助测算，不参与任何计费路径：倍率仍由
// 管理员在分组上手动设置。存在 settings 表里，避免为一张辅助页面加迁移。
const SettingKeyKiroCostConfig = "kiro_cost_config"

const (
	kiroCostMaxAccounts   = 500
	kiroCostMaxMargin     = 0.95
	kiroCostMaxWindowDays = 3650
	kiroCostQueryTimeout  = 15 * time.Second
)

// KiroCostAccountInput 是单个账号的成本输入。TotalCredits 为 nil 时页面
// 使用上游返回的最大可用积分。
type KiroCostAccountInput struct {
	PurchaseCost float64  `json:"purchase_cost"`
	TotalCredits *float64 `json:"total_credits,omitempty"`
	Note         string   `json:"note,omitempty"`
	// Excluded 为 true 时页面默认不把该账号纳入加权。
	Excluded bool `json:"excluded,omitempty"`
}

// KiroCostConfig 是成本测算页保存的全部输入。
type KiroCostConfig struct {
	// Margin 是毛利率（利润占售价的比例），0.3 表示每收 100 留 30 利润。
	Margin float64 `json:"margin"`
	// BalanceUnitPrice 是用户获得 1 单位余额（1 美元 API 额度）实际支付的
	// 金额，与采购成本同币种。nil 表示按充值倍率推算（1 / 充值倍率）。
	BalanceUnitPrice *float64                        `json:"balance_unit_price,omitempty"`
	WindowDays       int                             `json:"window_days"`
	Accounts         map[string]KiroCostAccountInput `json:"accounts"`
}

// KiroCostConfigView 是返回给页面的配置，附带推算默认值所需的站点参数。
type KiroCostConfigView struct {
	Config                    KiroCostConfig `json:"config"`
	BalanceRechargeMultiplier float64        `json:"balance_recharge_multiplier"`
}

// KiroCostStatRow 是某账号某模型在统计窗口内的积分与标准价汇总。
type KiroCostStatRow struct {
	AccountID int64  `json:"account_id"`
	Model     string `json:"model"`
	// Requests / Credit 覆盖窗口内全部计费的 Kiro 请求。
	Requests int64   `json:"requests"`
	Credit   float64 `json:"credit"`
	// Matched* 只统计能与 usage_logs 对上的请求，StandardCost 是这些请求
	// 按模型标准价（倍率 1）计算的费用，用来求每积分对应的 API 美元价值。
	MatchedRequests int64   `json:"matched_requests"`
	MatchedCredit   float64 `json:"matched_credit"`
	StandardCost    float64 `json:"standard_cost"`
}

// KiroCostStats 是统计接口的返回体。
type KiroCostStats struct {
	WindowDays int               `json:"window_days"`
	Since      *time.Time        `json:"since,omitempty"`
	Rows       []KiroCostStatRow `json:"rows"`
}

// ErrKiroCostInvalid 表示管理员输入不合法。
var ErrKiroCostInvalid = errors.New("kiro cost: invalid input")

// KiroCostService 为 Kiro 成本测算页提供配置读写与用量汇总。只读
// kiro_usage_meters 与 usage_logs，不修改任何核心表。
type KiroCostService struct {
	settings SettingRepository
	db       *sql.DB
}

// NewKiroCostService 创建成本测算服务。
func NewKiroCostService(settings SettingRepository, db *sql.DB) *KiroCostService {
	return &KiroCostService{settings: settings, db: db}
}

func defaultKiroCostConfig() KiroCostConfig {
	return KiroCostConfig{Margin: 0.3, WindowDays: 30, Accounts: map[string]KiroCostAccountInput{}}
}

// GetConfig 读取已保存的输入；从未保存过时返回默认值。
func (s *KiroCostService) GetConfig(ctx context.Context) (*KiroCostConfigView, error) {
	cfg := defaultKiroCostConfig()
	if s.settings != nil {
		raw, err := s.settings.GetValue(ctx, SettingKeyKiroCostConfig)
		if err == nil && strings.TrimSpace(raw) != "" {
			var saved KiroCostConfig
			if jerr := json.Unmarshal([]byte(raw), &saved); jerr == nil {
				cfg = saved
				if cfg.Accounts == nil {
					cfg.Accounts = map[string]KiroCostAccountInput{}
				}
			}
		}
	}
	return &KiroCostConfigView{Config: cfg, BalanceRechargeMultiplier: s.rechargeMultiplier(ctx)}, nil
}

func (s *KiroCostService) rechargeMultiplier(ctx context.Context) float64 {
	if s.settings == nil {
		return defaultBalanceRechargeMultiplier
	}
	raw, err := s.settings.GetValue(ctx, SettingBalanceRechargeMult)
	if err != nil {
		return defaultBalanceRechargeMultiplier
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return defaultBalanceRechargeMultiplier
	}
	return normalizeBalanceRechargeMultiplier(v)
}

func finiteNonNegative(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

// ValidateKiroCostConfig 校验管理员输入。
func ValidateKiroCostConfig(cfg *KiroCostConfig) error {
	if cfg == nil {
		return fmt.Errorf("%w: empty config", ErrKiroCostInvalid)
	}
	if !finiteNonNegative(cfg.Margin) || cfg.Margin > kiroCostMaxMargin {
		return fmt.Errorf("%w: margin must be between 0 and %.2f", ErrKiroCostInvalid, kiroCostMaxMargin)
	}
	if cfg.BalanceUnitPrice != nil && (!finiteNonNegative(*cfg.BalanceUnitPrice) || *cfg.BalanceUnitPrice == 0) {
		return fmt.Errorf("%w: balance_unit_price must be positive", ErrKiroCostInvalid)
	}
	if cfg.WindowDays < 0 || cfg.WindowDays > kiroCostMaxWindowDays {
		return fmt.Errorf("%w: window_days must be between 0 and %d", ErrKiroCostInvalid, kiroCostMaxWindowDays)
	}
	if len(cfg.Accounts) > kiroCostMaxAccounts {
		return fmt.Errorf("%w: too many accounts", ErrKiroCostInvalid)
	}
	for key, a := range cfg.Accounts {
		id, err := strconv.ParseInt(key, 10, 64)
		if err != nil || id <= 0 {
			return fmt.Errorf("%w: invalid account id %q", ErrKiroCostInvalid, key)
		}
		if !finiteNonNegative(a.PurchaseCost) {
			return fmt.Errorf("%w: purchase_cost of account %d", ErrKiroCostInvalid, id)
		}
		if a.TotalCredits != nil && !finiteNonNegative(*a.TotalCredits) {
			return fmt.Errorf("%w: total_credits of account %d", ErrKiroCostInvalid, id)
		}
		if len([]rune(a.Note)) > 200 {
			return fmt.Errorf("%w: note of account %d is too long", ErrKiroCostInvalid, id)
		}
	}
	return nil
}

// SaveConfig 校验并保存输入。
func (s *KiroCostService) SaveConfig(ctx context.Context, cfg *KiroCostConfig) error {
	if err := ValidateKiroCostConfig(cfg); err != nil {
		return err
	}
	if cfg.Accounts == nil {
		cfg.Accounts = map[string]KiroCostAccountInput{}
	}
	if s.settings == nil {
		return errors.New("kiro cost: settings repository unavailable")
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.settings.Set(ctx, SettingKeyKiroCostConfig, string(raw))
}

// kiroCostStatsSQL 按账号与模型汇总窗口内的上游积分，并关联 usage_logs 的
// 标准价费用（total_cost 是倍率 1 下的费用）。关联键与写入 meter 时一致：
// request_id + account_id。
const kiroCostStatsSQL = `
SELECT m.account_id,
       m.model,
       COUNT(*)                                                    AS requests,
       COALESCE(SUM(m.credit), 0)                                  AS credit,
       COUNT(u.id)                                                 AS matched_requests,
       COALESCE(SUM(m.credit) FILTER (WHERE u.id IS NOT NULL), 0)  AS matched_credit,
       COALESCE(SUM(u.total_cost), 0)                              AS standard_cost
  FROM kiro_usage_meters m
  LEFT JOIN usage_logs u
    ON u.request_id = m.request_id
   AND u.account_id = m.account_id
 WHERE m.billed
   AND m.credit IS NOT NULL
   AND m.request_id <> ''
   AND ($1::timestamptz IS NULL OR m.created_at >= $1)
 GROUP BY m.account_id, m.model
 ORDER BY m.account_id, credit DESC`

// Stats 汇总最近 windowDays 天（0 表示全部）的积分与标准价。
func (s *KiroCostService) Stats(ctx context.Context, windowDays int) (*KiroCostStats, error) {
	if windowDays < 0 || windowDays > kiroCostMaxWindowDays {
		return nil, fmt.Errorf("%w: window_days must be between 0 and %d", ErrKiroCostInvalid, kiroCostMaxWindowDays)
	}
	if s.db == nil {
		return nil, errors.New("kiro cost: database unavailable")
	}
	out := &KiroCostStats{WindowDays: windowDays, Rows: []KiroCostStatRow{}}
	var since any
	if windowDays > 0 {
		t := time.Now().Add(-time.Duration(windowDays) * 24 * time.Hour)
		out.Since = &t
		since = t
	}

	qctx, cancel := context.WithTimeout(ctx, kiroCostQueryTimeout)
	defer cancel()
	rows, err := s.db.QueryContext(qctx, kiroCostStatsSQL, since)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r KiroCostStatRow
		if err := rows.Scan(&r.AccountID, &r.Model, &r.Requests, &r.Credit,
			&r.MatchedRequests, &r.MatchedCredit, &r.StandardCost); err != nil {
			return nil, err
		}
		out.Rows = append(out.Rows, r)
	}
	return out, rows.Err()
}
