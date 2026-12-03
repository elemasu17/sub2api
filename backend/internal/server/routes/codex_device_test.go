package routes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexDeviceRoutesRequireJWTOnApproval(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	v1 := router.Group("/api/v1")
	h := &handler.Handlers{CodexDevice: &handler.CodexDeviceHandler{}}
	jwt := servermiddleware.JWTAuthMiddleware(func(c *gin.Context) { c.AbortWithStatus(http.StatusUnauthorized) })
	audit := servermiddleware.AuditLogMiddleware(func(c *gin.Context) { c.Next() })
	RegisterAuthRoutes(v1, h, jwt, audit, nil, nil, nil)
	RegisterUserRoutes(v1, h, jwt, audit, nil, nil)
	paths := map[string]bool{}
	for _, route := range router.Routes() {
		paths[route.Method+" "+route.Path] = true
	}
	for _, suffix := range []string{"auth/codex-device/start", "auth/codex-device/token", "auth/codex-device/ack", "codex-device/approve", "auth/codex-local/start", "auth/codex-local/exchange", "codex-local/approve"} {
		require.True(t, paths["POST /api/v1/"+suffix], suffix)
		require.False(t, paths["GET /api/v1/"+suffix], suffix)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/codex-device/approve", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/codex-local/approve", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}
