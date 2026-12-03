package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexApprovalGroupInput(t *testing.T) {
	for _, tc := range []struct {
		body string
		id   int64
	}{
		{`{"user_code":"code"}`, 9},
		{`{"group_id":12,"user_code":"code"}`, 12},
		{`{"user_code":"code","group_id":11}`, 11},
		{`{"user_code":"code","group_id":9}`, 9},
	} {
		code, group, err := readCodexGroupRequest(json.NewDecoder(strings.NewReader(tc.body)), true)
		require.NoError(t, err)
		require.Equal(t, "code", code)
		require.Equal(t, tc.id, group)
	}
	for _, body := range []string{
		`{}`, `{"group_id":12}`, `{"user_code":""}`, `{"user_code":"a","group_id":null}`,
		`{"user_code":"a","group_id":"12"}`, `{"user_code":"a","group_id":12.1}`,
		`{"user_code":"a","group_id":9,"group_id":12}`, `{"user_code":"a","user_code":"b"}`,
		`{"user_code":"a","Group_ID":11}`, `{"user_code":"a"} {}`,
	} {
		_, _, err := readCodexGroupRequest(json.NewDecoder(strings.NewReader(body)), true)
		require.Error(t, err)
	}
}

func TestCodexStartGroup(t *testing.T) {
	for _, tc := range []struct {
		query, body string
		group       int64
	}{
		{"", `{}`, 9}, {"?groups=1", `{"group_id":12}`, 12}, {"?groups=1", `{"group_id":11}`, 11}, {"?groups=1", `{"group_id":9}`, 9},
		{"?groups=1", `{}`, 0}, {"", `{"group_id":12}`, 0}, {"?groups=1", `{"user_code":"code","group_id":12}`, 0},
		{"?groups=0", `{}`, 0}, {"?groups=1&groups=1", `{"group_id":9}`, 0},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/start"+tc.query, strings.NewReader(tc.body))
		got, ok := codexStartGroup(c)
		if tc.group == 0 {
			require.False(t, ok)
			require.Equal(t, http.StatusBadRequest, w.Code)
		} else {
			require.True(t, ok)
			require.Equal(t, tc.group, got)
		}
	}
}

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
