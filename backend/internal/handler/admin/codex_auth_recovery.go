package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type codexAuthObserver interface {
	BeginCodexAuthObservation(context.Context, *service.Account, string) (*service.CodexAuthAttempt, error)
	FinishCodexAuthObservation(context.Context, *service.CodexAuthAttempt, *service.OpenAIQuotaUsage, error, time.Time) error
}

// Reject aliases, duplicates, omissions, null booleans and trailing values.
func decodeCodexRecovery(r io.Reader, id int64) (service.CodexAuthCommand, bool) {
	var cmd service.CodexAuthCommand
	keys := map[string]any{
		"contract_version": &cmd.ContractVersion, "cause": &cmd.Cause, "account_id": &cmd.AccountID,
		"failed_observation_id": &cmd.FailedObservationID, "failed_credential_generation": &cmd.FailedGeneration,
		"current_credential_generation": &cmd.CurrentGeneration, "revision": &cmd.Revision,
		"expected_status": &cmd.Status, "expected_schedulable": &cmd.Schedulable, "expected_group_ids": &cmd.Groups,
	}
	dec := json.NewDecoder(r)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return cmd, false
	}
	for dec.More() {
		k, err := dec.Token()
		key, ok := k.(string)
		if err != nil || !ok || keys[key] == nil || dec.Decode(keys[key]) != nil {
			return cmd, false
		}
		delete(keys, key)
	}
	end, err := dec.Token()
	return cmd, err == nil && end == json.Delim('}') && len(keys) == 0 && dec.Decode(new(any)) == io.EOF && cmd.Valid(id)
}

func (h *AccountHandler) RecoverCodexAuthError(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	ctx := c.Request.Context()
	p := adminaccess.RestrictedFromContext(ctx)
	if p == nil || p.KeyID == "" || c.Request.Method != http.MethodPost || !adminaccess.RouteAllowed(p.Policy, c.Request.Method, c.FullPath()) {
		response.Error(c, 403, "需要受限恢复权限")
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	cmd, valid := decodeCodexRecovery(http.MaxBytesReader(c.Writer, c.Request.Body, 16384), id)
	if err != nil || strconv.FormatInt(id, 10) != c.Param("id") || !valid || c.Request.URL.RawQuery != "" {
		response.BadRequest(c, "无效恢复请求")
		return
	}
	api, ok := h.adminService.(interface {
		RecoverCodexAuthError(context.Context, int64, service.CodexAuthCommand) (*service.CodexAuthReceipt, error)
	})
	if !ok {
		response.Error(c, 503, "恢复服务不可用")
		return
	}
	data, err := api.RecoverCodexAuthError(ctx, id, cmd)
	if err != nil {
		switch infraerrors.Code(err) {
		case 403, 404, 409:
			response.ErrorFrom(c, err)
		default:
			response.Error(c, 503, "恢复状态不可用")
		}
		return
	}
	response.Success(c, data)
}
