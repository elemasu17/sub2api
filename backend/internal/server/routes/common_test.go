package routes

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/pkg/sysutil"
	"github.com/Wei-Shaw/sub2api/internal/server/drain"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestHealthRouteSupportsGetAndHeadWithBootID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterCommonRoutes(r, nil, nil)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/health", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, "method=%s", method)
		require.Equal(t, sysutil.BootID(), rec.Header().Get(sysutil.BootIDHeader), "method=%s", method)
	}

	drain.Begin()
	// Drain state cannot be reversed in production, so verify 503 only if drain was not already set;
	// restore via Begin check. Note: routes package tests do not depend on drain.Draining() == false.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/health", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code, "draining method=%s", method)
		require.Equal(t, sysutil.BootID(), rec.Header().Get(sysutil.BootIDHeader), "draining method=%s", method)
	}
}

func TestRegisterCommonRoutesReadyWithoutDataPlane(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterCommonRoutes(r, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, req)

	if resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", resp.Code, http.StatusServiceUnavailable)
	}
}

func TestCheckDataPlaneReadyRejectsStandby(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`SELECT pg_is_in_recovery\(\)`).
		WillReturnRows(sqlmock.NewRows([]string{"pg_is_in_recovery"}).AddRow(true))

	if err := checkDataPlaneReady(context.Background(), db, redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})); err == nil {
		t.Fatal("standby database should be rejected")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestCheckDataPlaneReadyRejectsNilClients(t *testing.T) {
	var db *sql.DB
	if err := checkDataPlaneReady(context.Background(), db, nil); err == nil {
		t.Fatal("nil data-plane clients should be rejected")
	}
}
