package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/kiro"
	"github.com/gin-gonic/gin"
)

// SettingKeyKiroUsageConfig holds the Kiro metering parameters as JSON:
//
//	{
//	  "default_hit_ratio": 1.0,
//	  "group_hit_ratio": {"2": 0.8},
//	  "models": {"claude-sonnet-4.6": {"k": 4.08e-6, "c0": 0.0192, "output_ratio": 37.4}}
//	}
//
// models is keyed by the Kiro (dot-form) model id; k / c0 / output_ratio come
// from tools/kiro_calibrate.py fit. With them, the cache split is solved from
// the upstream credit; a model without k falls back to the local cache
// simulation scaled by the group's hit ratio.
const SettingKeyKiroUsageConfig = "kiro_usage_config"

const kiroUsageConfigTTL = 30 * time.Second

type kiroModelMeterParams struct {
	K           float64 `json:"k"`
	C0          float64 `json:"c0"`
	OutputRatio float64 `json:"output_ratio,omitempty"`
}

type kiroUsageConfig struct {
	DefaultHitRatio *float64                        `json:"default_hit_ratio,omitempty"`
	GroupHitRatio   map[string]float64              `json:"group_hit_ratio,omitempty"`
	Models          map[string]kiroModelMeterParams `json:"models,omitempty"`
}

func (c *kiroUsageConfig) params(model string, groupID *int64) kiro.MeterParams {
	p := kiro.MeterParams{HitRatio: 1}
	if c == nil {
		return p
	}
	if c.DefaultHitRatio != nil {
		p.HitRatio = *c.DefaultHitRatio
	}
	if groupID != nil {
		if r, ok := c.GroupHitRatio[int64Key(*groupID)]; ok {
			p.HitRatio = r
		}
	}
	if m, ok := c.Models[strings.ToLower(strings.TrimSpace(model))]; ok {
		p.K, p.C0, p.OutputRatio = m.K, m.C0, m.OutputRatio
	}
	return p
}

func int64Key(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// kiroUsageMeter loads the metering config and persists per-attempt evidence.
// All dependencies are optional: with none set it uses defaults (hit ratio 1,
// no credit derivation) and writes nothing.
type kiroUsageMeter struct {
	settings SettingRepository
	db       *sql.DB

	mu       sync.Mutex
	cached   *kiroUsageConfig
	loadedAt time.Time
}

func newKiroUsageMeter(settings SettingRepository, db *sql.DB) *kiroUsageMeter {
	return &kiroUsageMeter{settings: settings, db: db}
}

func (m *kiroUsageMeter) config(ctx context.Context) *kiroUsageConfig {
	if m == nil || m.settings == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cached != nil && time.Since(m.loadedAt) < kiroUsageConfigTTL {
		return m.cached
	}
	cfg := &kiroUsageConfig{}
	raw, err := m.settings.GetValue(ctx, SettingKeyKiroUsageConfig)
	if err == nil && strings.TrimSpace(raw) != "" {
		if jerr := json.Unmarshal([]byte(raw), cfg); jerr != nil {
			slog.Warn("kiro_usage_config_invalid", "error", jerr)
			cfg = &kiroUsageConfig{}
		}
	}
	m.cached, m.loadedAt = cfg, time.Now()
	return cfg
}

// Params returns the metering parameters for a model within a group.
func (m *kiroUsageMeter) Params(ctx context.Context, model string, groupID *int64) kiro.MeterParams {
	return m.config(ctx).params(model, groupID)
}

// kiroMeterRecord is one row of kiro_usage_meters.
type kiroMeterRecord struct {
	RequestID     string
	AccountID     int64
	APIKeyID      *int64
	GroupID       *int64
	Model         string
	StopReason    string
	Billed        bool
	Uncached      int
	Cacheable     int
	Output        int
	Result        kiro.MeterResult
	SimulatedRead int
	Params        kiro.MeterParams
	Credit        *float64
	ContextPct    *float64
}

// Record writes the evidence row asynchronously; failures are logged and never
// affect the request.
func (m *kiroUsageMeter) Record(rec kiroMeterRecord) {
	if m == nil || m.db == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var k, c0 *float64
		if rec.Params.K > 0 {
			k, c0 = &rec.Params.K, &rec.Params.C0
		}
		_, err := m.db.ExecContext(ctx, `
			INSERT INTO kiro_usage_meters (
				request_id, account_id, api_key_id, group_id, model, stop_reason, billed,
				uncached_input_tokens, cacheable_input_tokens, output_tokens,
				cache_read_tokens, cache_write_tokens, cache_source, simulated_read_tokens,
				hit_ratio, param_k, param_c0, credit, context_usage_pct
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`,
			rec.RequestID, rec.AccountID, rec.APIKeyID, rec.GroupID, rec.Model, rec.StopReason, rec.Billed,
			rec.Uncached, rec.Cacheable, rec.Output,
			rec.Result.CacheReadTokens, rec.Result.CacheWriteTokens, rec.Result.Source, rec.SimulatedRead,
			rec.Params.HitRatio, k, c0, rec.Credit, rec.ContextPct,
		)
		if err != nil {
			slog.Warn("kiro_usage_meter_insert_failed", "account_id", rec.AccountID, "error", err)
		}
	}()
}

// kiroGroupIDFromContext returns the API key's group id for this request.
func kiroGroupIDFromContext(c *gin.Context) *int64 {
	if k := kiroAPIKeyFromContext(c); k != nil {
		return k.GroupID
	}
	return nil
}

func kiroAPIKeyIDFromContext(c *gin.Context) *int64 {
	if k := kiroAPIKeyFromContext(c); k != nil && k.ID != 0 {
		id := k.ID
		return &id
	}
	return nil
}

func kiroAPIKeyFromContext(c *gin.Context) *APIKey {
	if c == nil {
		return nil
	}
	v, ok := c.Get("api_key")
	if !ok {
		return nil
	}
	k, _ := v.(*APIKey)
	return k
}

// kiroMeterRequestID uses the same identity the usage log uses, so meter rows
// can be joined to usage_logs.request_id.
func kiroMeterRequestID(ctx context.Context) string {
	return resolveUsageBillingRequestID(ctx, "")
}
