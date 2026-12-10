package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type sessionSubscriptionRequest struct {
	AccessToken   string `json:"access_token"`
	Workspace     string `json:"chatgpt_account_id"`
	ObservationID string `json:"observation_id"`
}

type sessionSubscriptionObservation struct {
	ObservationID    string    `json:"observation_id"`
	Source           string    `json:"source"`
	ObservedAt       time.Time `json:"observed_at"`
	WorkspaceBinding string    `json:"workspace_binding"`
	Status           string    `json:"token_status"`
	Reason           string    `json:"reason_code"`
	Plan             *string   `json:"plan_type"`
}

type sessionUsageReader interface {
	QuerySessionUsage(context.Context, string, string) (*service.OpenAIQuotaUsage, error)
}

// SessionSubscription probes an already saved OAuth session without creating a
// remote account or replaying the one-shot OAuth code exchange.
func (h *OpenAIOAuthHandler) SessionSubscription(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	if principal := adminaccess.FromContext(c.Request.Context()); principal != nil &&
		(principal.KeyID == "" || !principal.Policy.FullAccess && !slices.Contains(principal.Policy.GlobalPermissions, "openai.oauth.authorize")) {
		response.Forbidden(c, "OAuth authorization is not permitted")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 65536)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	var input sessionSubscriptionRequest
	if err := decoder.Decode(&input); err != nil {
		response.BadRequest(c, "Invalid session subscription request")
		return
	}
	var tail any
	u, err := uuid.Parse(input.ObservationID)
	if decoder.Decode(&tail) != io.EOF || err != nil || u.Version() != 4 || input.ObservationID != u.String() ||
		len(input.AccessToken) == 0 || len(input.AccessToken) > 32768 || len(input.Workspace) == 0 || len(input.Workspace) > 256 {
		response.BadRequest(c, "Invalid session subscription request")
		return
	}
	reader, ok := h.quotaService.(sessionUsageReader)
	if !ok {
		response.Error(c, http.StatusServiceUnavailable, "Subscription read unavailable")
		return
	}
	bound := sha256.Sum256([]byte(input.ObservationID + "\n" + input.Workspace))
	result := sessionSubscriptionObservation{ObservationID: input.ObservationID, Source: "wham_usage", ObservedAt: time.Now().UTC(),
		WorkspaceBinding: hex.EncodeToString(bound[:]), Status: "unknown", Reason: "workspace_unconfirmed"}
	usage, readErr := reader.QuerySessionUsage(c.Request.Context(), input.AccessToken, input.Workspace)
	result.ObservedAt = time.Now().UTC()
	if readErr != nil {
		result.Reason = "quota_unavailable"
		if infraerrors.Code(readErr) == http.StatusUnauthorized && infraerrors.Reason(readErr) == "OPENAI_QUOTA_UPSTREAM_ERROR" {
			result.Status, result.Reason = "invalid", "upstream_unauthorized"
		}
	} else if usage != nil && usage.AccountID != "" && usage.AccountID == input.Workspace {
		result.Status, result.Reason = "valid", "upstream_accepted"
		if plan := service.KnownOpenAIPlan(usage.PlanType); plan != "" {
			result.Plan = &plan
		}
	}
	response.Success(c, result)
}
