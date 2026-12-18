package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func (h *AccountHandler) CodexPoolPolicy(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	ctx := c.Request.Context()
	p := adminaccess.RestrictedFromContext(ctx)
	if p == nil || !adminaccess.RouteAllowed(p.Policy, c.Request.Method, c.FullPath()) {
		response.Error(c, 403, "需要受限号池管理权限")
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "无效账号")
		return
	}
	var cmd *service.PoolPolicyCommand
	if c.Request.Method == http.MethodPut {
		cmd = new(service.PoolPolicyCommand)
		dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(cmd) != nil || dec.Decode(new(any)) != io.EOF || !cmd.Valid() {
			response.BadRequest(c, "无效号池操作")
			return
		}
	}
	api, ok := h.adminService.(interface {
		CodexPoolPolicy(context.Context, int64, *service.PoolPolicyCommand) (*service.PoolPolicyView, error)
	})
	if !ok {
		response.Error(c, 503, "号池服务不可用")
		return
	}
	data, err := api.CodexPoolPolicy(ctx, id, cmd)
	if err != nil {
		switch infraerrors.Code(err) {
		case 403, 404, 409:
			response.ErrorFrom(c, err)
		default:
			response.Error(c, 503, "号池状态不可用")
		}
		return
	}
	response.Success(c, data)
}
