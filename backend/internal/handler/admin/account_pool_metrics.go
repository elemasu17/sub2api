package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// GetBatchPoolMetrics handles both scoped and full admin requests. No shared
// cache: the visibility of an account and its group labels can change.
func (h *AccountHandler) GetBatchPoolMetrics(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var req struct {
		AccountIDs []int64 `json:"account_ids"`
		AsOf       *string `json:"as_of"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
		response.BadRequest(c, "无效的账号统计请求")
		return
	}
	if h.accountUsageService == nil {
		response.Error(c, http.StatusServiceUnavailable, "账户统计不可用")
		return
	}
	data, err := h.accountUsageService.GetBatchPoolMetrics(c.Request.Context(), req.AccountIDs, req.AsOf)
	switch {
	case errors.Is(err, service.ErrPoolMetricsInvalid):
		response.BadRequest(c, "请指定 1 至 100 个正整数账户 ID 和有效观测时间")
	case errors.Is(err, service.ErrPoolMetricsHidden):
		response.Error(c, http.StatusNotFound, "账户不存在")
	case errors.Is(err, service.ErrPoolMetricsBudget):
		response.Error(c, http.StatusUnprocessableEntity, "统计超过读取预算，请缩小批次")
	case err != nil:
		response.Error(c, http.StatusServiceUnavailable, "账户统计不可用")
	default:
		// Match the GW client's 1 MiB response limit before writing headers.
		payload, err := json.Marshal(response.Response{Message: "success", Data: data})
		if err != nil {
			response.Error(c, http.StatusServiceUnavailable, "账户统计不可用")
			return
		}
		if len(payload) > 1<<20 {
			response.Error(c, http.StatusUnprocessableEntity, "统计超过响应预算，请缩小批次")
			return
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", payload)
	}
}
