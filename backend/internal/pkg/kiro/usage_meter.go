package kiro

import "math"

// Anthropic prompt-cache price weights relative to the base input price.
// Cache misses inside the cacheable prefix are billed as a fresh cache write.
const (
	CacheReadWeight  = 0.1
	CacheWriteWeight = 1.25
	// DefaultOutputRatio is Claude's output/input price ratio (all current
	// Sonnet/Opus/Haiku tiers price output at 5x input).
	DefaultOutputRatio = 5.0
)

// Meter sources recorded per request.
const (
	MeterSourceNone      = "none"      // nothing cacheable in this request
	MeterSourceCredit    = "credit"    // cache split derived from upstream credit
	MeterSourceSimulated = "simulated" // local cache simulation (no credit or no k)
	MeterSourceUpstream  = "upstream"  // non-zero cache tokens reported by Kiro itself
)

// MeterParams are the per-model calibration parameters plus the per-group hit
// ratio used by the local simulation fallback.
type MeterParams struct {
	// K is credits per input-equivalent token. K <= 0 disables credit derivation.
	K float64
	// C0 is the fixed credit overhead Kiro adds to every request.
	C0 float64
	// OutputRatio is the output/input price ratio; <= 0 means DefaultOutputRatio.
	OutputRatio float64
	// HitRatio (0..1) scales the simulated cache read; the unmatched rest of the
	// cacheable prefix is billed as a cache write.
	HitRatio float64
}

// MeterInput is everything counted locally for one request, plus what Kiro returned.
type MeterInput struct {
	// Uncached is the input after the last cache breakpoint (never cacheable).
	Uncached int
	// Cacheable is the input up to the last cache breakpoint (0 if under the
	// model's minimum cacheable size).
	Cacheable int
	Output    int
	// SimulatedRead is the part of Cacheable the local tracker found still cached.
	SimulatedRead int
	Credit        float64
	HasCredit     bool
	// UpstreamRead / UpstreamWrite are cache tokens Kiro itself reported. When
	// either is non-zero they are authoritative and override any derivation.
	UpstreamRead  int
	UpstreamWrite int
	// UpstreamTokens is metadataEvent.tokenUsage. When present it replaces every
	// local count (input, output and cache split).
	UpstreamTokens *TokenUsage
}

// MeterResult is the token split that gets billed.
type MeterResult struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	Source           string
}

// ResolveMeter splits the cacheable prefix into cache read / cache write.
//
// With an upstream credit and calibrated K, the split is solved directly from
//
//	E = (credit - C0)/K - OutputRatio*Output          (input-equivalent tokens)
//	E = Uncached + 1.25*Write + 0.1*Read,  Read + Write = Cacheable
//	=> Read = (Uncached + 1.25*Cacheable - E) / 1.15, clamped to [0, Cacheable]
//
// Otherwise it falls back to the local simulation scaled by HitRatio.
func ResolveMeter(in MeterInput, p MeterParams) MeterResult {
	uncached := max(in.Uncached, 0)
	cacheable := max(in.Cacheable, 0)
	out := MeterResult{InputTokens: uncached, OutputTokens: max(in.Output, 0), Source: MeterSourceNone}
	if u := in.UpstreamTokens; u.Valid() {
		return MeterResult{
			InputTokens:      max(u.UncachedInputTokens, 0),
			OutputTokens:     max(u.OutputTokens, 0),
			CacheReadTokens:  max(u.CacheReadInputTokens, 0),
			CacheWriteTokens: max(u.CacheWriteInputTokens, 0),
			Source:           MeterSourceUpstream,
		}
	}
	if in.UpstreamRead > 0 || in.UpstreamWrite > 0 {
		out.CacheReadTokens, out.CacheWriteTokens = max(in.UpstreamRead, 0), max(in.UpstreamWrite, 0)
		out.InputTokens = max(uncached+cacheable-out.CacheReadTokens-out.CacheWriteTokens, 0)
		out.Source = MeterSourceUpstream
		return out
	}
	if cacheable == 0 {
		return out
	}

	ratio := p.OutputRatio
	if ratio <= 0 {
		ratio = DefaultOutputRatio
	}

	var read int
	if in.HasCredit && p.K > 0 {
		equiv := (in.Credit-p.C0)/p.K - ratio*float64(out.OutputTokens)
		r := (float64(uncached) + CacheWriteWeight*float64(cacheable) - equiv) / (CacheWriteWeight - CacheReadWeight)
		read = clampInt(int(math.Round(r)), 0, cacheable)
		out.Source = MeterSourceCredit
	} else {
		hit := math.Min(math.Max(p.HitRatio, 0), 1)
		read = clampInt(int(math.Floor(hit*float64(in.SimulatedRead))), 0, cacheable)
		out.Source = MeterSourceSimulated
	}

	out.CacheReadTokens = read
	out.CacheWriteTokens = cacheable - read
	return out
}

// CacheableSplit returns (uncached, cacheable) for a request whose total local
// input count is total, using the profile's last breakpoint as the cacheable
// prefix. A prefix under the model's minimum cacheable size is not cacheable.
func CacheableSplit(profile *PromptCacheProfile, total int) (uncached, cacheable int) {
	total = max(total, 0)
	if profile == nil || len(profile.breakpoints) == 0 {
		return total, 0
	}
	last := profile.breakpoints[len(profile.breakpoints)-1]
	cacheable = min(last.cumulativeTokens, total)
	if cacheable < MinCacheableTokensForModel(profile.model) {
		return total, 0
	}
	return total - cacheable, cacheable
}

// CacheWriteTTLSplit splits a cache write into the 5m / 1h price tiers using the
// profile breakpoints' TTLs, for the range [read, read+write).
func CacheWriteTTLSplit(profile *PromptCacheProfile, read, write int) (fiveMin, oneHour int) {
	fiveMin, oneHour = promptCacheTTLBreakdown(profile, read, write)
	if rest := write - fiveMin - oneHour; rest > 0 {
		fiveMin += rest
	}
	return fiveMin, oneHour
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
