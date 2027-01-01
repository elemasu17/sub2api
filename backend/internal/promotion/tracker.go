// Package promotion attaches optional offline marketing attribution to new accounts.
package promotion

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const cookieName = "__Host-aibj-promotion"

var tokenPattern = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")

type trackerKey struct{}
type attribution struct {
	token   string
	expires int64
}

type Tracker struct {
	endpoint string
	key      string
	client   *http.Client
}

func Configured() *Tracker {
	origin, key := os.Getenv("AIBJ_PROMOTION_ORIGIN"), os.Getenv("AIBJ_PROMOTION_RELAY_KEY")
	if origin == "" && key == "" {
		return nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || origin != "https://"+u.Host || len(key) < 32 || len(key) > 256 || strings.IndexFunc(key, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		log.Print("promotion tracking disabled: invalid configuration")
		return nil
	}
	return &Tracker{endpoint: origin + "/_promotion/relay", key: key, client: &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

type result struct {
	OK      bool  `json:"ok"`
	Expires int64 `json:"expires"`
}

func (t *Tracker) post(ctx context.Context, body any) (result, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return result{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(data))
	if err != nil {
		return result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Promotion-Key", t.key)
	resp, err := t.client.Do(req)
	if err != nil {
		return result{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result{}, errors.New("unexpected promotion response")
	}
	var r result
	err = json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&r)
	return r, err
}

func (t *Tracker) sign(value string) string {
	mac := hmac.New(sha256.New, []byte(t.key))
	mac.Write([]byte("promo-cookie-v1:" + value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (t *Tracker) Claim(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var in struct {
		Token string `json:"token"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 128))
	decoder.DisallowUnknownFields()
	if c.GetHeader("X-Promotion-Claim") != "1" || c.ContentType() != "application/json" ||
		decoder.Decode(&in) != nil || decoder.Decode(&struct{}{}) != io.EOF || !tokenPattern.MatchString(in.Token) {
		c.Status(400)
		return
	}
	r, err := t.post(c.Request.Context(), map[string]any{"op": "claim", "token": in.Token})
	ttl := r.Expires - time.Now().Unix()
	if err != nil || ttl <= 0 || ttl > 30*86400+60 {
		c.Status(204)
		return
	}
	value := fmt.Sprintf("%s.%d", in.Token, r.Expires)
	http.SetCookie(c.Writer, &http.Cookie{Name: cookieName, Value: value + "." + t.sign(value), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(ttl)})
	c.Status(204)
}

// Only requests routed through the public authentication group can attach attribution.
// Login and verification alone never add a row.
func (t *Tracker) Attach(c *gin.Context) {
	raw, err := c.Cookie(cookieName)
	if err != nil || len(raw) > 120 {
		return
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || !tokenPattern.MatchString(parts[0]) || !hmac.Equal([]byte(parts[2]), []byte(t.sign(parts[0]+"."+parts[1]))) {
		return
	}
	until, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || until <= time.Now().Unix() {
		return
	}
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), trackerKey{}, attribution{parts[0], until}))
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Capture runs inside the user creation transaction. A failed optional insert is rolled
// back to a savepoint, while a rollback of the outer transaction also discards the event.
func Capture(ctx context.Context, tx executor, userID int64) {
	src, ok := ctx.Value(trackerKey{}).(attribution)
	now := time.Now().Unix()
	if !ok || now >= src.expires {
		return
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT aibj_promotion"); err != nil {
		log.Print("promotion savepoint unavailable")
		return
	}
	// Never queue a registration behind maintenance on the optional outbox table.
	_, err := tx.ExecContext(ctx, "LOCK TABLE promotion_registrations IN ROW EXCLUSIVE MODE NOWAIT")
	if err == nil {
		_, err = tx.ExecContext(ctx, "INSERT INTO promotion_registrations(user_id,action_id,registered) VALUES($1,$2,$3) ON CONFLICT(user_id) DO NOTHING", userID, src.token, now)
	}
	if err != nil {
		_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT aibj_promotion")
		log.Print("promotion capture unavailable")
	}
	_, _ = tx.ExecContext(ctx, "RELEASE SAVEPOINT aibj_promotion")
}
