package routes

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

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
