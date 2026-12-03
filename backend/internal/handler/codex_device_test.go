package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexDeviceDisabledAndRequiresUser(t *testing.T) {
	h := &CodexDeviceHandler{}
	t.Setenv("CODEX_DEVICE_ENABLED", "")
	for _, f := range []func(*gin.Context){h.Start, h.Token, h.Acknowledge, h.Approve} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		f(c)
		require.Equal(t, http.StatusNotFound, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	}
	t.Setenv("CODEX_DEVICE_ENABLED", "true")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	h.Approve(c)
	require.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestCodexDeviceInputRejectsUnknownOrTrailingJSON(t *testing.T) {
	for _, tc := range []struct{ field, body string }{
		{"", `{"group_id":9}`}, {"", `{} {}`}, {"", `null`}, {"device_code", `{}`},
		{"device_code", `{"device_code":"one","group_id":9}`}, {"user_code", `{"user_code":"one","user_code":"two"}`},
		{"device_code", `{"device_code":false}`}, {"user_code", `{"USER_CODE":"one"}`},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
		_, ok := codexDeviceInput(c, tc.field)
		require.False(t, ok)
		require.Equal(t, http.StatusBadRequest, w.Code)
	}
}
