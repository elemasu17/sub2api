package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type usageObservation struct {
	ObservationID string     `json:"observation_id"`
	AccountID     int64      `json:"remote_account_id"`
	Source        string     `json:"source"`
	ObservedAt    time.Time  `json:"observed_at"`
	Status        string     `json:"token_status"`
	Reason        string     `json:"reason_code"`
	WeeklyUsed    *float64   `json:"weekly_used_percent"`
	WeeklyReset   *int64     `json:"weekly_reset_at"`
	FiveHourUsed  *float64   `json:"five_hour_used_percent"`
	FiveHourReset *int64     `json:"five_hour_reset_at"`
	Plan          *string    `json:"plan_type"`
	LastSampleAt  *time.Time `json:"last_sample_at,omitempty"`
}

// workspaceFailureReason reports a bound 402 rejection of the selected workspace, only when the caller asks for it.
func workspaceFailureReason(c *gin.Context, readErr error) string {
	if c.GetHeader("X-Codex-Workspace-Failure") != "1" || len(c.Request.Header.Values("X-Codex-Workspace-Failure")) != 1 ||
		infraerrors.Reason(readErr) != "OPENAI_QUOTA_UPSTREAM_ERROR" {
		return ""
	}
	var app *infraerrors.ApplicationError
	if !errors.As(readErr, &app) || app == nil {
		return ""
	}
	switch app.Metadata[service.QuotaWorkspaceFailureKey] {
	case "payment_required":
		return "upstream_payment_required"
	case "workspace_deactivated":
		return "workspace_deactivated"
	}
	return ""
}

func scopedOAuthBinding(a *service.Account) gin.H {
	generation := service.CodexPoolGeneration(a)
	if generation == "" {
		return nil
	}
	return gin.H{"generation": generation, "workspace_id": a.GetChatGPTAccountID(), "user_id": a.GetChatGPTUserID()}
}

func (h *OpenAIOAuthHandler) observationAccount(c *gin.Context, id int64) (*service.Account, bool) {
	if adminaccess.RestrictedFromContext(c.Request.Context()) != nil {
		return scopedAuthorizedAccount(c, h.adminService, id, "openai.quota.read", true)
	}
	if h.adminService == nil {
		response.Error(c, 503, "Account lookup unavailable")
		return nil, false
	}
	a, err := h.adminService.GetAccount(c.Request.Context(), id)
	if err != nil || a == nil || a.ID != id {
		response.Error(c, 404, "Account unavailable")
		return nil, false
	}
	return a, true
}

func workspaceBinding(nonce string, id int64, workspace string) string {
	sum := sha256.Sum256([]byte(nonce + "\n" + strconv.FormatInt(id, 10) + "\n" + workspace))
	return hex.EncodeToString(sum[:])
}

type windowQuotaReader interface {
	QueryUsageWindow(context.Context, *service.Account) (*service.OpenAIQuotaUsage, error)
}

func (h *OpenAIOAuthHandler) LastForwardedWeekly(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "Invalid account")
		return
	}
	account, ok := h.observationAccount(c, id)
	if !ok {
		return
	}
	response.Success(c, gin.H{"remote_account_id": id, "source": "forwarded_response", "sample": service.LastForwardedWeekly(account, time.Now())})
}

func (h *OpenAIOAuthHandler) CodexUsageObservation(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	nonce := c.GetHeader("X-Codex-Observation-Id")
	if u, e := uuid.Parse(nonce); err != nil || id <= 0 || e != nil || u.Version() != 4 || nonce != u.String() ||
		len(c.Request.Header.Values("X-Codex-Observation-Id")) != 1 || len(c.Request.Header.Values("X-Codex-Workspace-Binding")) > 1 {
		response.BadRequest(c, "Invalid observation request")
		return
	}
	before, ok := h.observationAccount(c, id)
	if !ok {
		return
	}
	result := usageObservation{ObservationID: nonce, AccountID: id, Source: "wham_usage", ObservedAt: time.Now().UTC(), Status: "unknown", Reason: "workspace_unconfirmed"}
	generation := service.CodexPoolGeneration(before)
	if generation == "" || c.GetHeader("X-Codex-Workspace-Binding") != workspaceBinding(nonce, id, before.GetChatGPTAccountID()) {
		response.Success(c, result)
		return
	}
	if history, ok := h.quotaService.(interface {
		LastQuotaSample(*service.Account) *time.Time
	}); ok && generation != "" {
		result.LastSampleAt = history.LastQuotaSample(before)
	}
	reader, ok := h.quotaService.(windowQuotaReader)
	if !ok {
		response.Error(c, 503, "Quota read unavailable")
		return
	}
	observer, _ := h.adminService.(codexAuthObserver)
	var attempt *service.CodexAuthAttempt
	if observer != nil && before.Status == service.StatusError && !before.Schedulable {
		attempt, err = observer.BeginCodexAuthObservation(c.Request.Context(), before, nonce)
		if err != nil {
			response.Error(c, 409, "Observation unavailable")
			return
		}
	}
	u, readErr := reader.QueryUsageWindow(c.Request.Context(), before)
	result.ObservedAt = time.Now().UTC()
	after, ok := h.observationAccount(c, id)
	if !ok {
		return
	}
	if attempt != nil && observer.FinishCodexAuthObservation(c.Request.Context(), attempt, u, readErr, result.ObservedAt) != nil {
		response.Error(c, 409, "Observation changed")
		return
	}
	if service.CodexPoolGeneration(after) != generation {
		result.Reason = "credential_changed"
	} else if readErr != nil {
		result.Reason = "quota_unavailable"
		if infraerrors.Code(readErr) == http.StatusUnauthorized && infraerrors.Reason(readErr) == "OPENAI_QUOTA_UPSTREAM_ERROR" {
			result.Status, result.Reason = "invalid", "upstream_unauthorized"
		} else if reason := workspaceFailureReason(c, readErr); reason != "" {
			// Opt-in: older callers keep reading quota_unavailable for these upstream rejections.
			result.Reason = reason
		}
	} else if u != nil && u.AccountID != "" && u.AccountID == before.GetChatGPTAccountID() {
		result.Status, result.Reason = "valid", "upstream_accepted"
		if h.scopedOpenAIHasPermission(c, id, "accounts.identity.read", false) {
			if plan := service.KnownOpenAIPlan(u.PlanType); plan != "" {
				result.Plan = &plan
			}
		}
		if u.RateLimit != nil {
			for _, w := range []*service.OpenAIRateLimitWindow{u.RateLimit.PrimaryWindow, u.RateLimit.SecondaryWindow} {
				if w == nil || w.LimitWindowSeconds != 604800 {
					continue
				}
				if w.UsedPercent != nil && *w.UsedPercent >= 0 && *w.UsedPercent <= 100 {
					result.WeeklyUsed = w.UsedPercent
				}
				if w.ResetAt > 0 {
					result.WeeklyReset = &w.ResetAt
				}
				break
			}
			for _, w := range []*service.OpenAIRateLimitWindow{u.RateLimit.PrimaryWindow, u.RateLimit.SecondaryWindow} {
				if w == nil || w.LimitWindowSeconds != 18000 {
					continue
				}
				if w.UsedPercent != nil && *w.UsedPercent >= 0 && *w.UsedPercent <= 100 {
					result.FiveHourUsed = w.UsedPercent
				}
				if w.ResetAt > 0 {
					result.FiveHourReset = &w.ResetAt
				}
				break
			}
		}
	}
	response.Success(c, result)
}
