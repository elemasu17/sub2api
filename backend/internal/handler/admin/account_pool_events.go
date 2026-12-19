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

func (h *AccountHandler) GetBatchPoolEvents(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	var input struct {
		IDs []int64 `json:"account_ids"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF {
		response.BadRequest(c, "无效事件查询")
		return
	}
	result, err := h.accountUsageService.GetBatchPoolEvents(c.Request.Context(), input.IDs)
	switch {
	case errors.Is(err, service.ErrPoolEventsInvalid):
		response.BadRequest(c, "请指定 1 至 100 个正整数账户 ID")
	case errors.Is(err, service.ErrPoolEventsHidden):
		response.Error(c, 404, "账户不存在")
	case errors.Is(err, service.ErrPoolMetricsBudget):
		response.Error(c, http.StatusUnprocessableEntity, "事件统计超过读取预算，请缩小批次")
	case err != nil:
		response.Error(c, 503, "事件统计不可用")
	default:
		payload, err := json.Marshal(response.Response{Message: "success", Data: result})
		if err != nil {
			response.Error(c, http.StatusServiceUnavailable, "事件统计不可用")
			return
		}
		if len(payload) > 1<<20 {
			response.Error(c, http.StatusUnprocessableEntity, "事件统计超过响应预算，请缩小批次")
			return
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", payload)
	}
}
