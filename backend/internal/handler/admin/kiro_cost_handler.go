package admin

import (
	_ "embed"
	"errors"
	"net/http"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// kiroCostPageHTML 是独立的 Kiro 成本测算页。它通过后台"自定义菜单"以同源
// iframe 嵌入，不改动 sub2api 的路由、侧边栏和 Vue 构建。
//
//go:embed kiro_cost_page.html
var kiroCostPageHTML []byte

// kiroCostPageCSP 只允许页面自身的内联脚本/样式和同源接口调用，且只能被
// 同源页面嵌入。
const kiroCostPageCSP = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"

// KiroCostHandler 提供 Kiro 成本测算页及其接口。
type KiroCostHandler struct {
	svc *service.KiroCostService
}

// NewKiroCostHandler 创建 handler。
func NewKiroCostHandler(svc *service.KiroCostService) *KiroCostHandler {
	return &KiroCostHandler{svc: svc}
}

// Page 返回静态页面。页面本身不含任何数据，数据接口仍走管理员鉴权，
// 因此页面路由无需鉴权（浏览器加载 iframe 时无法带 Authorization 头）。
// GET /kiro-cost
func (h *KiroCostHandler) Page(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("X-Frame-Options", "SAMEORIGIN")
	c.Header("Content-Security-Policy", kiroCostPageCSP)
	c.Data(http.StatusOK, "text/html; charset=utf-8", kiroCostPageHTML)
}

// GetConfig 读取测算输入。
// GET /api/v1/admin/kiro/cost/config
func (h *KiroCostHandler) GetConfig(c *gin.Context) {
	view, err := h.svc.GetConfig(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, view)
}

// SaveConfig 保存测算输入。
// PUT /api/v1/admin/kiro/cost/config
func (h *KiroCostHandler) SaveConfig(c *gin.Context) {
	var cfg service.KiroCostConfig
	if err := c.ShouldBindJSON(&cfg); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if err := h.svc.SaveConfig(c.Request.Context(), &cfg); err != nil {
		if errors.Is(err, service.ErrKiroCostInvalid) {
			response.BadRequest(c, err.Error())
			return
		}
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, cfg)
}

// Stats 返回窗口内按账号、模型汇总的积分与标准价。
// GET /api/v1/admin/kiro/cost/stats?days=30
func (h *KiroCostHandler) Stats(c *gin.Context) {
	days := 30
	if raw := c.Query("days"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			response.BadRequest(c, "Invalid days")
			return
		}
		days = v
	}
	stats, err := h.svc.Stats(c.Request.Context(), days)
	if err != nil {
		if errors.Is(err, service.ErrKiroCostInvalid) {
			response.BadRequest(c, err.Error())
			return
		}
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, stats)
}
