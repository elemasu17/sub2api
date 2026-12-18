package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// Enforce one explicit value per field. Default JSON struct decoding accepts
// duplicate names and case aliases, including contradictory stop conditions.
func decodeCodexDelete(r io.Reader, id int64) (service.CodexDeleteCondition, bool) {
	var cmd service.CodexDeleteCondition
	fields := map[string]any{
		"contract_version": &cmd.ContractVersion, "account_id": &cmd.AccountID,
		"expected_credential_generation": &cmd.ExpectedGeneration, "expected_revision": &cmd.ExpectedRevision,
		"expected_schedulable": &cmd.ExpectedSchedulable,
	}
	dec := json.NewDecoder(r)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return cmd, false
	}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok || fields[key] == nil || dec.Decode(fields[key]) != nil {
			return cmd, false
		}
		delete(fields, key)
	}
	end, err := dec.Token()
	return cmd, err == nil && end == json.Delim('}') && len(fields) == 0 && dec.Decode(new(any)) == io.EOF && cmd.Valid(id)
}

// Use a distinct route: a legacy DELETE would silently ignore preconditions.
func (h *AccountHandler) DeleteCodexIfClosed(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	ctx := c.Request.Context()
	p := adminaccess.RestrictedFromContext(ctx)
	if p == nil || p.KeyID == "" || c.Request.Method != http.MethodPost || !adminaccess.RouteAllowed(p.Policy, c.Request.Method, c.FullPath()) {
		response.Error(c, 403, "操作未授权")
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	cmd, valid := decodeCodexDelete(http.MaxBytesReader(c.Writer, c.Request.Body, 2048), id)
	if err != nil || strconv.FormatInt(id, 10) != c.Param("id") || !valid || c.Request.URL.RawQuery != "" {
		response.BadRequest(c, "无效删除条件")
		return
	}
	api, ok := h.adminService.(interface {
		DeleteCodexIfClosed(context.Context, int64, service.CodexDeleteCondition) (*service.CodexDeleteReceipt, error)
	})
	if !ok {
		response.Error(c, 503, "受限账户服务不可用")
		return
	}
	receipt, err := api.DeleteCodexIfClosed(ctx, id, cmd)
	if err != nil {
		scopedAdminAccountError(c, err)
		return
	}
	response.Success(c, receipt)
}
