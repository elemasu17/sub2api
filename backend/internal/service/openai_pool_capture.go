package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// No caller-supplied text survives unless it resolves to an approved ID.
var poolKnownModels = func() map[string]bool {
	ids := map[string]bool{}
	for _, m := range openai.DefaultModelIDs() {
		ids[m] = true
	}
	return ids
}()

func poolSafeModel(raw string) string {
	if len(raw) > 256 {
		return ""
	}
	id := canonicalizeOpenAIModelAliasSpelling(raw)
	if len(id) > 80 || (CodexPoolModelFamily(id) == "" && !poolKnownModels[id]) {
		return ""
	}
	return strings.Clone(id)
}

type poolEventSink interface {
	PoolEventsEnabled() bool
	BeginPoolAttempt(int64, string, time.Time)
	EnqueuePoolEvent(PoolSample)
}

type poolCaptureKey struct{}
type PoolCapture struct {
	sink            poolEventSink
	base            PoolSample
	current         *PoolSample
	evidence        poolTerminalEvidence
	confirmed       bool
	admitted        bool
	writer          *poolOutputWriter
	compositeTarget string
}

func (s *OpenAIGatewayService) BeginPoolCapture(c *gin.Context, model, protocol string, stream bool, group *int64) *PoolCapture {
	if s == nil {
		return nil
	}
	sink, ok := s.usageLogRepo.(poolEventSink)
	if !ok || !sink.PoolEventsEnabled() {
		return nil
	}
	// Compact has its own protocol, including the body-triggered v2 form
	// on /responses. It must not reset the ordinary inference denominator.
	if isOpenAIResponsesCompactPath(c) || isOpenAINativeCompactionV2(c) {
		return nil
	}
	p := &PoolCapture{sink: sink, base: PoolSample{EntryID: uuid.NewString(), EnteredAt: time.Now().UTC(), Protocol: protocol, Stream: stream, Outcome: "unknown"}}
	// Middleware may already have rewritten model. Keep the public contract
	// separate from the composite target and the per-attempt channel mapping.
	ctx := c.Request.Context()
	routed := poolSafeModel(model)
	p.base.Requested = routed
	public, hasPublic := RequestedPublicModelFromContext(ctx)
	if hasPublic {
		p.base.Requested = poolSafeModel(public)
	}
	target, hasTarget := ResolvedUpstreamModelFromContext(ctx)
	source, _ := CompositeRouteSourceFromContext(ctx)
	if hasTarget || source == CompositeRouteSourceExplicit {
		p.compositeTarget = poolSafeModel(target)
		p.base.Conflict = !hasPublic || p.compositeTarget == "" || p.compositeTarget != routed
	}
	if group != nil {
		id := *group
		p.base.GroupID = &id
	}
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), poolCaptureKey{}, p))
	if stream {
		p.writer = &poolOutputWriter{ResponseWriter: c.Writer, start: p.base.EnteredAt}
		c.Writer = p.writer
	}
	return p
}

func poolCapture(ctx context.Context) *PoolCapture {
	p, _ := ctx.Value(poolCaptureKey{}).(*PoolCapture)
	return p
}

func (p *PoolCapture) Queue(start time.Time, failed bool) {
	if p == nil {
		return
	}
	p.base.QueueMS += time.Since(start).Milliseconds()
	if failed {
		p.admitted = true
		p.base.Outcome = "queue_failed"
	}
}

func (p *PoolCapture) Selection(err error, empty bool) {
	if p == nil {
		return
	}
	p.admitted = true
	if (err == nil && empty) || errors.Is(err, ErrNoAvailableAccounts) || errors.Is(err, ErrNoAvailableCompactAccounts) {
		p.base.Outcome = "no_candidate"
	}
}

func (p *PoolCapture) Map(mapped string) {
	if p != nil {
		p.base.Mapped = poolSafeModel(mapped)
	}
}

func (p *PoolCapture) Finish(c *gin.Context) {
	if p == nil {
		return
	}
	if p.writer != nil && c.Writer == p.writer {
		c.Writer = p.writer.ResponseWriter
	}
	p.writer.clearLine()
	if !p.admitted {
		return
	}
	if p.current != nil {
		p.finishAttempt(nil, false)
	}
	// One separate, account-less admission record per logical request. No
	// candidate and queue failures never get charged to a random account.
	p.base.OccurredAt = time.Now().UTC()
	p.base.CompletionMS = p.base.OccurredAt.Sub(p.base.EnteredAt).Milliseconds()
	p.base.ID = uuid.NewString()
	if p.writer != nil {
		p.base.FirstTextMS = p.writer.first()
	}
	p.sink.EnqueuePoolEvent(p.base)
}

type poolSentKey struct{}

// Capture from the final request body at construction, before compression.
// Never retain a body slice or derive a send from a billing fallback.
func withPoolSentModel(ctx context.Context, body []byte) context.Context {
	if poolCapture(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, poolSentKey{}, poolUniqueModel(gjson.ParseBytes(body)))
}

func poolUniqueModel(obj gjson.Result) string {
	var model string
	count := 0
	obj.ForEach(func(k, v gjson.Result) bool {
		if k.Str == "model" {
			count++
			if v.Type == gjson.String {
				model = poolSafeModel(v.Str)
			}
		}
		return count < 2
	})
	if count != 1 {
		return ""
	}
	return model
}

func (p *PoolCapture) startAttempt(req *http.Request, a *Account) {
	if p == nil || a == nil || !a.IsOpenAIOAuth() {
		return
	}
	if p.current != nil {
		p.finishAttempt(nil, false)
	}
	// Also exclude native compact sends at the transport boundary. Other
	// unverified sends must still mark a gap, including a changed endpoint.
	if req.URL != nil && (req.URL.Path == "/backend-api/codex/responses/compact" ||
		strings.HasPrefix(req.URL.Path, "/backend-api/codex/responses/compact/")) {
		return
	}
	row := p.base
	row.ID = uuid.NewString()
	row.Outcome = "failed"
	row.AccountID = a.ID
	row.Sent, _ = req.Context().Value(poolSentKey{}).(string)
	at := time.Now().UTC().Truncate(time.Microsecond)
	row.AttemptedAt = &at
	revision := a.UpdatedAt.UTC()
	if !revision.IsZero() {
		row.Revision = &revision
	}
	if officialCodexRequest(req, a) {
		row.Generation = CodexPoolGeneration(a)
	}
	p.sink.BeginPoolAttempt(a.ID, row.Generation, at)
	p.evidence = poolTerminalEvidence{}
	p.current = &row
	p.confirmed = false
}

func (p *PoolCapture) headers(resp *http.Response, err error, a *Account) {
	if p == nil || p.current == nil || a.ID != p.current.AccountID {
		return
	}
	row := p.current
	if err != nil || resp == nil {
		row.Kind = "network"
		return
	}
	if !officialCodexRequest(resp.Request, a) || CodexPoolGeneration(a) != row.Generation {
		row.Generation = ""
	}
	p.confirmed = resp.StatusCode >= 200 && resp.StatusCode < 300
	switch resp.StatusCode {
	case 401:
		row.Kind = "unauthorized"
	case 403:
		row.Kind = "forbidden"
	case 429:
		row.Kind = "unknown_429"
	default:
		if resp.StatusCode >= 500 {
			row.Kind = "upstream_5xx"
		}
	}
}

func recordPool429(ctx context.Context, resp *http.Response, body []byte) {
	if resp.StatusCode != 429 {
		return
	}
	if p := poolCapture(ctx); p != nil && p.current != nil {
		p.current.Kind = pool429Kind(resp.Header, body)
	}
}

// gjson.Get returns the first value for a repeated key. Check all evidence
// keys before using a declaration, including escaped spellings of the same key.
func poolUniqueEvidenceFields(obj gjson.Result) bool {
	if !obj.IsObject() {
		return false
	}
	seen := make(map[string]bool)
	unique := true
	obj.ForEach(func(k, _ gjson.Result) bool {
		switch k.Str {
		case "response", "model", "status", "status_code", "type", "error", "code", "scope", "incomplete_details":
			if seen[k.Str] {
				unique = false
				return false
			}
			seen[k.Str] = true
		}
		return true
	})
	return unique
}

func pool429Kind(h http.Header, b []byte) string {
	if disposition, _ := classifyOpenAIOAuth429(h, nil); disposition == openAIOAuth429Quota5h || disposition == openAIOAuth429Quota7d {
		return "quota"
	}
	if len(b) > 65536 || !gjson.ValidBytes(b) {
		return "unknown_429"
	}
	// Inspect the whole envelope even for an in-band error. Selecting only
	// response.error would discard conflicting outer declarations.
	root := gjson.ParseBytes(b)
	response := root.Get("response")
	if response.Get("response").Exists() {
		return "unknown_429"
	}
	var detail gjson.Result
	for _, obj := range []gjson.Result{root, response} {
		if !obj.Exists() {
			continue
		}
		if !poolUniqueEvidenceFields(obj) || obj.Get("scope").Exists() || obj.Get("code").Exists() {
			return "unknown_429"
		}
		if typ := obj.Get("type"); typ.Exists() && typ.Str != "error" && typ.Str != "response.failed" {
			return "unknown_429"
		}
		if status := obj.Get("status"); status.Exists() && status.Str != "failed" && status.String() != "429" {
			return "unknown_429"
		}
		if status := obj.Get("status_code"); status.Exists() && status.String() != "429" {
			return "unknown_429"
		}
		if err := obj.Get("error"); err.Exists() {
			if detail.Exists() || !poolUniqueEvidenceFields(err) {
				return "unknown_429"
			}
			detail = err
		}
	}
	for _, key := range []string{"status", "status_code"} {
		if status := detail.Get(key); status.Exists() && status.String() != "429" {
			return "unknown_429"
		}
	}
	return pool429DetailKind(detail)
}

func pool429DetailKind(detail gjson.Result) string {
	scope := detail.Get("scope")
	if scope.Exists() && scope.Str != "account" && scope.Str != "model" {
		return "unknown_429"
	}
	code, typ := detail.Get("code"), detail.Get("type")
	kind := ""
	for _, field := range []gjson.Result{code, typ} {
		if !field.Exists() {
			continue
		}
		var candidate string
		switch field.Str {
		case "rate_limit_exceeded":
			continue // Generic, requires independent scope evidence.
		case "account_rate_limit_exceeded":
			candidate = "account_rate"
		case "usage_limit_reached", "insufficient_quota", "quota_exceeded":
			candidate = "quota"
		case "billing_hard_limit_reached", "billing_not_active":
			candidate = "billing"
		case "concurrency_limit_exceeded", "too_many_concurrent_requests":
			candidate = "concurrency"
		case "model_rate_limit_exceeded", "model_capacity_exceeded":
			candidate = "model_rate"
		case "server_overloaded", "overloaded_error":
			candidate = "overload"
		default:
			return "unknown_429"
		}
		if kind != "" && kind != candidate {
			return "unknown_429"
		}
		kind = candidate
	}
	switch kind {
	case "":
		if scope.Str == "model" && (code.Str == "rate_limit_exceeded" || typ.Str == "rate_limit_exceeded") {
			return "model_rate"
		}
		if scope.Str == "account" && code.Str == "rate_limit_exceeded" {
			return "account_rate"
		}
		return "unknown_429"
	case "account_rate":
		if scope.Str == "model" || code.Str != "account_rate_limit_exceeded" {
			return "unknown_429"
		}
	case "model_rate":
		if scope.Str == "account" {
			return "unknown_429"
		}
	}
	return kind
}

// The gateway chooses the first error status for forwarding. For incident
// classification, let pool429Kind cross-check every level when 429 is present.
func poolStreamErrorStatus(payload []byte) int {
	for _, path := range openAIStreamErrorStatusPaths {
		if gjson.GetBytes(payload, path).String() == "429" {
			return http.StatusTooManyRequests
		}
	}
	return openAIStreamUpstreamErrorStatus(payload)
}

// The forwarding and billing paths prefer payload.type. Neither may erase
// contradictory evidence from the original SSE event line for pool decisions.
func (p *PoolCapture) checkSSEEvent(name, effective string) {
	if p == nil || p.current == nil {
		return
	}
	p.evidence.sse = true
	if name = strings.TrimSpace(name); name != "" && name != effective {
		p.evidence.conflict = true
	}
}

// Inspect raw compatibility frames before the converter injects a type,
// rewrites fields, or discards malformed JSON.
func observePoolCompatFrame(c *gin.Context, frame openAICompatSSEFrame) {
	if c == nil || c.Request == nil {
		return
	}
	if p := poolCapture(c.Request.Context()); p != nil && p.current != nil {
		p.evidence.sse = true
		p.evidence.observe([]byte(frame.Data), strings.TrimSpace(frame.EventType))
	}
}

type poolTerminalEvidence struct {
	model, kind                 string
	terminals                   int
	sse                         bool
	completed, conflict, failed bool
}

func (e *poolTerminalEvidence) observe(payload []byte, event string) {
	if len(payload) == 0 || string(payload) == "[DONE]" {
		return
	}
	if !gjson.ValidBytes(payload) {
		e.conflict = true
		return
	}
	root := gjson.ParseBytes(payload)
	response := root.Get("response")
	if event == "" {
		event = root.Get("type").Str
	}
	// A bare JSON response and a generic done event need an explicit
	// completed status. The SSE sentinel alone is never evidence.
	terminal := root
	if response.Exists() {
		terminal = response
		if response.Get("response").Exists() {
			e.conflict = true
		}
	}
	success := event == "response.completed" ||
		(event == "response.done" || !e.sse && event == "") && terminal.Get("status").Str == "completed"
	failure := event == "error" || isUpstreamResponseModelTerminalEvent(event) && !success
	for _, obj := range []gjson.Result{root, response} {
		if !obj.Exists() {
			continue
		}
		if !poolUniqueEvidenceFields(obj) {
			e.conflict = true
		}
		if typ := obj.Get("type"); typ.Exists() && (typ.Str == "" || typ.Str != event) {
			e.conflict = true
		}
		if obj.Get("error").Type != gjson.Null || obj.Get("incomplete_details").Type != gjson.Null {
			failure = true
		}
		if status := obj.Get("status"); status.Exists() {
			switch status.Str {
			case "completed":
				if !success {
					e.conflict = true
				}
			case "in_progress", "queued":
				if success {
					e.conflict = true
				}
			default:
				failure = true
			}
		}
		if status := obj.Get("status_code"); status.Exists() && status.String() != "200" {
			failure = true
		}
		if model := obj.Get("model"); model.Exists() {
			id := poolSafeModel(model.Str)
			if id == "" || e.model != "" && e.model != id {
				e.conflict = true
			}
			e.model = id
		}
	}
	if success || failure {
		// Count declarations even when they lack a usable model. A later
		// success must never repair or replace an earlier terminal.
		e.terminals++
		if e.terminals > 1 || success && failure {
			e.conflict = true
		}
	}
	if failure {
		e.failed = true
		status := poolStreamErrorStatus(payload)
		switch {
		case status == http.StatusTooManyRequests:
			e.kind = pool429Kind(nil, payload)
		case e.kind != "":
			// A second terminal cannot replace a previous failure.
		case status == http.StatusUnauthorized:
			e.kind = "unauthorized"
		case status == http.StatusForbidden:
			e.kind = "forbidden"
		}
	}
	if success {
		e.completed = terminal.Get("model").Str != "" && e.model != ""
	}
}

func (p *PoolCapture) CompleteForward(c *gin.Context, result *OpenAIForwardResult, err error) {
	if p == nil {
		return
	}
	ok := err == nil && result != nil && !result.ClientDisconnect && c.Request.Context().Err() == nil && c.Writer.Status()/100 == 2
	if p.current != nil {
		p.finishAttempt(result, ok)
	}
}

func (p *PoolCapture) finishAttempt(result *OpenAIForwardResult, ok bool) {
	row := p.current
	p.current = nil
	row.OccurredAt = time.Now().UTC()
	row.CompletionMS = row.OccurredAt.Sub(row.EnteredAt).Milliseconds()
	if row.Kind == "" && p.evidence.kind != "" {
		row.Kind = p.evidence.kind
	}
	row.Response = p.evidence.model
	row.Conflict = row.Conflict || p.evidence.conflict
	if result != nil {
		row.Conflict = row.Conflict || result.UpstreamResponseModelConflict
		if result.UpstreamResponseModel != "" && poolSafeModel(result.UpstreamResponseModel) != row.Response {
			row.Conflict = true
		}
	}
	row.Terminal = ok && p.confirmed && !row.Conflict && p.evidence.terminals == 1 && p.evidence.completed && !p.evidence.failed
	if row.Kind == "account_rate" && (row.Conflict || row.Generation == "") {
		row.Kind = "unknown_429"
	}
	if p.writer != nil {
		row.FirstTextMS = p.writer.first()
	}
	if row.Kind == "" && p.confirmed {
		req, sent, res := CodexPoolModelFamily(row.Requested), CodexPoolModelFamily(row.Sent), CodexPoolModelFamily(row.Response)
		if ok {
			row.Outcome = "unknown"
		}
		if row.Terminal && row.Sent != "" && row.Requested != "" {
			sameRoute := p.compositeTarget == "" || poolEquivalent(row.Requested, p.compositeTarget)
			if sameRoute && poolEquivalent(row.Requested, row.Mapped) &&
				poolEquivalent(row.Requested, row.Sent) && poolEquivalent(row.Sent, row.Response) {
				row.Outcome = "success"
			} else {
				row.Outcome = "mismatch"
			}
		}
		astraRoute := p.compositeTarget == "" || CodexPoolModelFamily(p.compositeTarget) == "astra"
		switch {
		case row.Terminal && row.Generation != "" && req == "astra" && astraRoute &&
			CodexPoolModelFamily(row.Mapped) == "astra" && sent == "astra" && res == "luna":
			row.Kind = "astra_to_luna"
		case !row.Terminal, row.Requested == "", (req == "astra" || sent == "astra") && row.Outcome != "success", res == "luna" && sent != res:
			row.Kind = "model_hint"
		}
	}
	p.base.Outcome = row.Outcome
	p.sink.EnqueuePoolEvent(*row)
}

// The only short-name equivalence in catalog v1 is gpt-6 -> gpt-6-astra.
// Do not assume that two revisions in the same family are interchangeable.
func poolEquivalent(a, b string) bool {
	return a != "" && (a == b || (a == "gpt-6" && b == "gpt-6-astra") || (b == "gpt-6" && a == "gpt-6-astra"))
}
