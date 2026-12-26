//go:build unit

package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestKiroCostPageHeadersAndNoSecrets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	h := NewKiroCostHandler(nil)
	r.GET("/api/v1/kiro-cost", h.Page)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/kiro-cost?token=abc", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "SAMEORIGIN", w.Header().Get("X-Frame-Options"))
	require.Contains(t, w.Header().Get("Content-Security-Policy"), "frame-ancestors 'self'")
	require.Contains(t, w.Header().Get("Content-Security-Policy"), "connect-src 'self'")
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	body := w.Body.String()
	require.Contains(t, body, "Kiro 成本测算")
	require.NotContains(t, body, "abc", "页面不得回显 URL 里的令牌")
	// 页面只调用同源的管理接口。
	require.False(t, strings.Contains(body, "http://") || strings.Contains(body, "https://"), "页面不得引用外部地址")
}
