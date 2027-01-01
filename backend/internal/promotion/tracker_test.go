package promotion

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestPromotionCookie(t *testing.T) {
	t.Setenv("AIBJ_PROMOTION_ORIGIN", "https://brand.example.org")
	t.Setenv("AIBJ_PROMOTION_RELAY_KEY", uuid.NewString())
	tracker := Configured()
	require.NotNil(t, tracker)
	token := uuid.NewString()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Promotion-Key") != tracker.key {
			w.WriteHeader(401)
			return
		}
		fmt.Fprintf(w, "{\"expires\":%d}", time.Now().Unix()+60)
	}))
	defer upstream.Close()
	tracker.endpoint = upstream.URL
	req := httptest.NewRequest(http.MethodPost, "/api/v1/promotion/claim", strings.NewReader(`{"token":"`+token+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Promotion-Claim", "1")
	out := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(out)
	c.Request = req
	tracker.Claim(c)
	cookies := out.Result().Cookies()
	require.Len(t, cookies, 1)
	ck := cookies[0]
	require.True(t, ck.HttpOnly && ck.Secure && ck.Domain == "" && ck.Path == "/")
	attach := func(value string) any {
		c.Request = httptest.NewRequest("POST", "/api/v1/auth/register", nil)
		c.Request.AddCookie(&http.Cookie{Name: cookieName, Value: value})
		tracker.Attach(c)
		return c.Request.Context().Value(trackerKey{})
	}
	require.Equal(t, token, attach(ck.Value).(attribution).token)
	require.Nil(t, attach(ck.Value+"a"))
	stale := token + ".1"
	require.Nil(t, attach(stale+"."+tracker.sign(stale)))
	t.Setenv("AIBJ_PROMOTION_ORIGIN", "http://brand.example.org")
	require.Nil(t, Configured())
}

// Uses a session-local table on an explicitly selected, socket-only test database.
func TestPromotionPostgres(t *testing.T) {
	socket := os.Getenv("AIBJ_PROMOTION_TEST_SOCKET")
	if socket == "" {
		t.Skip("requires local PostgreSQL test socket")
	}
	require.True(t, strings.HasPrefix(socket, "/tmp/") && !strings.ContainsAny(socket, " \n\t'"))
	db, err := sql.Open("postgres", "host="+socket+" port=56324 dbname=promo_test sslmode=disable")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec("CREATE TEMP TABLE promo_dummy (n integer); SET search_path TO pg_temp")
	require.NoError(t, err)
	ent := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	ctx := context.Background()
	token := uuid.NewString()
	attributed := context.WithValue(ctx, trackerKey{}, attribution{token, time.Now().Unix() + 60})
	create := func(c context.Context, rollback bool) {
		tx, err := ent.Tx(c)
		require.NoError(t, err)
		defer tx.Rollback()
		Capture(c, tx.Client(), 1)
		_, err = tx.Client().ExecContext(c, "INSERT INTO promo_dummy VALUES(1)")
		require.NoError(t, err)
		if rollback {
			require.NoError(t, tx.Rollback())
		} else {
			require.NoError(t, tx.Commit())
		}
	}
	create(attributed, false) // no migration yet, cannot poison signup
	mig, err := os.ReadFile("../../migrations/261_promotion_registrations.sql")
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		_, err = db.Exec(string(mig))
		require.NoError(t, err)
	}
	create(ctx, false)
	create(attributed, true)
	create(context.WithValue(ctx, trackerKey{}, attribution{token, 1}), false)
	var n int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM promotion_registrations").Scan(&n))
	require.Zero(t, n)
	create(attributed, false)
	create(attributed, false)
	var mu sync.Mutex
	var events []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]any
		_ = json.NewDecoder(r.Body).Decode(&data)
		mu.Lock()
		defer mu.Unlock()
		if data["op"] == "signup" {
			if data["token"] != token || len(data) != 4 {
				t.Error("unexpected attribution fields")
			}
			events = append(events, data["event"].(string))
			if len(events) == 1 {
				w.WriteHeader(503)
				return
			}
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	tracker := &Tracker{key: uuid.NewString(), endpoint: upstream.URL, client: upstream.Client()}
	require.NoError(t, tracker.flush(ctx, db))
	_, err = db.Exec("UPDATE promotion_registrations SET next_attempt=now()")
	require.NoError(t, err)
	require.NoError(t, tracker.flush(ctx, db))
	require.NoError(t, tracker.flush(ctx, db))
	require.NoError(t, db.QueryRow("SELECT count(*) FROM promotion_registrations WHERE delivered_at IS NOT NULL").Scan(&n))
	require.Equal(t, 1, n)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, events, 2)
	require.Equal(t, events[0], events[1])
}
