package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"net/http"
	"regexp"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const CodexLegacyGroupID int64 = 9
const codexSessionSeconds = 900

var (
	codexUserCode   = regexp.MustCompile("^[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}$")
	codexBinding    = regexp.MustCompile("^[a-f0-9]{64}$")
	codexDeviceCode = regexp.MustCompile("^[A-Za-z0-9_-]{43}$")
	errCodexGone    = infraerrors.New(http.StatusGone, "CODEX_DEVICE_EXPIRED", "Invalid or expired pairing")
	errCodexUsed    = infraerrors.New(http.StatusConflict, "CODEX_DEVICE_USED", "Pairing has already been used")
	errCodexGroup   = infraerrors.Forbidden("CODEX_GROUP_UNAVAILABLE", "Selected group is unavailable for this account")
)

type CodexDeviceStart struct {
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	ExpiresIn  int    `json:"expires_in"`
	Interval   int    `json:"interval"`
}

type CodexDeviceResult struct {
	Status  string `json:"status"`
	APIKey  string `json:"api_key,omitempty"`
	GroupID int64  `json:"group_id,omitempty"`
	// EmailMasked tells the helper which account approved it, e.g. al***@qq.com.
	EmailMasked string `json:"email_masked,omitempty"`
}

type CodexDeviceService struct {
	DB   *dbent.Client
	Keys *APIKeyService
}

func codexHash(code string) []byte {
	sum := sha256.Sum256([]byte(code))
	return sum[:]
}

func newCodexCodes() (CodexDeviceStart, error) {
	var device [32]byte
	var visible [8]byte
	if _, err := rand.Read(device[:]); err != nil {
		return CodexDeviceStart{}, err
	}
	if _, err := rand.Read(visible[:]); err != nil {
		return CodexDeviceStart{}, err
	}
	s := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(visible[:])
	return CodexDeviceStart{
		DeviceCode: base64.RawURLEncoding.EncodeToString(device[:]),
		UserCode:   s[:4] + "-" + s[4:8] + "-" + s[8:12],
		ExpiresIn:  codexSessionSeconds, Interval: 5,
	}, nil
}

func (s *CodexDeviceService) Start(ctx context.Context, groupID int64) (CodexDeviceStart, error) {
	if codexDeviceGroupName(groupID) == "" {
		return CodexDeviceStart{}, infraerrors.New(http.StatusBadRequest, "CODEX_DEVICE_INVALID_GROUP", "Unsupported Codex group")
	}
	start, err := newCodexCodes()
	if err != nil {
		return start, err
	}
	if err := s.cleanupDeviceGrants(ctx); err != nil {
		return CodexDeviceStart{}, err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO codex_device_sessions(device_hash,user_code_hash,expires_at,group_id)
		VALUES ($1,$2,now()+$3 * interval '1 second',$4)`, codexHash(start.DeviceCode), codexHash(start.UserCode), start.ExpiresIn, groupID)
	return start, err
}

func (s *CodexDeviceService) cleanupDeviceGrants(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `WITH expired AS (
		SELECT device_hash FROM codex_device_sessions WHERE expires_at <= now() ORDER BY expires_at LIMIT 100 FOR UPDATE SKIP LOCKED
	), removed AS (
		DELETE FROM codex_device_sessions WHERE device_hash IN (SELECT device_hash FROM expired) RETURNING api_key_id, acknowledged
	) UPDATE api_keys SET deleted_at=now(), updated_at=now() WHERE deleted_at IS NULL AND expires_at <= now()
	AND id IN (SELECT api_key_id FROM removed WHERE NOT acknowledged)`)
	return err
}

func ValidateCodexMailSession(ctx context.Context, db *dbent.Client, code, binding string) error {
	if !codexUserCode.MatchString(code) || !codexBinding.MatchString(binding) {
		return errCodexGone
	}
	rows, err := db.QueryContext(ctx, `SELECT 1 FROM codex_device_sessions WHERE user_code_hash=$1 AND user_id IS NULL AND expires_at>now()
		UNION ALL SELECT 1 FROM codex_local_authorizations WHERE user_code_hash=$1 AND user_id IS NULL AND expires_at>now()`, codexHash(code))
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return errCodexGone
	}
	return nil
}

type codexGrant struct {
	user, key, version sql.NullInt64
	group              int64
	expiry             time.Time
	active             bool
}

func loadCodexGrant(ctx context.Context, client *dbent.Client, byUserCode bool, code string) (codexGrant, error) {
	selector := "device_hash"
	if byUserCode {
		selector = "user_code_hash"
	}
	rows, err := client.QueryContext(ctx, `SELECT user_id,api_key_id,token_version,expires_at,acknowledged,group_id FROM codex_device_sessions
		WHERE `+selector+`=$1 AND expires_at>now() FOR UPDATE`, codexHash(code))
	if err != nil {
		return codexGrant{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return codexGrant{}, err
		}
		return codexGrant{}, errCodexGone
	}
	var grant codexGrant
	err = rows.Scan(&grant.user, &grant.key, &grant.version, &grant.expiry, &grant.active, &grant.group)
	return grant, err
}

// CodexClaudeGroupID is the Claude group that the AIBJ Connect helper pairs
// Claude Desktop with. It is served by Kiro accounts, not OpenAI ones.
const CodexClaudeGroupID int64 = 18

type codexDeviceGroup struct {
	name, platform, keyName string
}

// Only these groups can be paired from the desktop helpers. Approval also
// requires the stored group to keep this exact name and platform.
func codexDeviceGroupFor(groupID int64) (codexDeviceGroup, bool) {
	switch groupID {
	case CodexLegacyGroupID:
		return codexDeviceGroup{"特惠010", PlatformOpenAI, "Codex Desktop"}, true
	case 11:
		return codexDeviceGroup{"稳定015", PlatformOpenAI, "Codex Desktop"}, true
	case 12:
		return codexDeviceGroup{"稳定020", PlatformOpenAI, "Codex Desktop"}, true
	case CodexClaudeGroupID:
		return codexDeviceGroup{"正价Kiro-Claude", PlatformKiro, "Claude Desktop"}, true
	default:
		return codexDeviceGroup{}, false
	}
}

func codexDeviceGroupName(groupID int64) string {
	g, _ := codexDeviceGroupFor(groupID)
	return g.name
}

// Check status and eligibility again on approval, delivery and activation.
func (s *CodexDeviceService) eligible(ctx context.Context, uid, groupID int64) (*User, error) {
	want, ok := codexDeviceGroupFor(groupID)
	if !ok {
		return nil, errCodexGroup
	}
	u, err := s.Keys.userRepo.GetByID(ctx, uid)
	if err != nil {
		return nil, err
	}
	g, err := s.Keys.groupRepo.GetByIDLite(ctx, groupID)
	if err != nil {
		if errors.Is(err, ErrGroupNotFound) {
			return nil, errCodexGroup
		}
		return nil, err
	}
	if !u.IsActive() || !g.IsActive() || g.ID != groupID || g.Name != want.name || g.Platform != want.platform || !s.Keys.canUserBindGroup(ctx, u, g) {
		return nil, errCodexGroup
	}
	return u, nil
}

func (s *CodexDeviceService) Approve(ctx context.Context, code string, uid, groupID int64) error {
	if !codexUserCode.MatchString(code) || uid <= 0 {
		return errCodexGone
	}
	tx, err := s.DB.Tx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	g, err := loadCodexGrant(ctx, tx.Client(), true, code)
	if err != nil {
		return err
	}
	if g.group != groupID {
		return infraerrors.New(http.StatusConflict, "CODEX_DEVICE_GROUP_MISMATCH", "Group does not match the selection in the terminal")
	}
	if g.user.Valid && (g.active || g.user.Int64 != uid) {
		return errCodexUsed
	}
	u, err := s.eligible(ctx, uid, groupID)
	if err != nil {
		return err
	}
	_, err = tx.Client().ExecContext(ctx, `UPDATE codex_device_sessions SET user_id=$2,token_version=$3 WHERE user_code_hash=$1`, codexHash(code), uid, resolvedTokenVersion(u))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Token and acknowledgement serialize on the grant. An incomplete installation
// can re-read its own provisional key until expiry, but cannot leave a permanent key.
func (s *CodexDeviceService) Exchange(ctx context.Context, code string, ack bool) (CodexDeviceResult, error) {
	if !codexDeviceCode.MatchString(code) {
		return CodexDeviceResult{}, errCodexGone
	}
	tx, err := s.DB.Tx(ctx)
	if err != nil {
		return CodexDeviceResult{}, err
	}
	defer tx.Rollback()
	ctx = dbent.NewTxContext(ctx, tx)
	g, err := loadCodexGrant(ctx, tx.Client(), false, code)
	if err != nil {
		return CodexDeviceResult{}, err
	}
	if g.active {
		if ack {
			return CodexDeviceResult{Status: "active"}, nil
		}
		return CodexDeviceResult{}, errCodexUsed
	}
	if ack && !g.key.Valid {
		return CodexDeviceResult{}, errCodexUsed
	}
	if !g.user.Valid {
		return CodexDeviceResult{Status: "pending"}, nil
	}
	u, err := s.eligible(ctx, g.user.Int64, g.group)
	if err != nil {
		return CodexDeviceResult{}, err
	}
	if !g.version.Valid || g.version.Int64 != resolvedTokenVersion(u) {
		return CodexDeviceResult{}, errCodexGone
	}
	key, err := s.provisionalKey(ctx, tx.Client(), g, code)
	if err != nil {
		return CodexDeviceResult{}, err
	}
	result := CodexDeviceResult{Status: "approved", APIKey: key, GroupID: g.group, EmailMasked: CodexMaskedEmail(u.Email)}
	if ack {
		_, err = tx.Client().ExecContext(ctx, `UPDATE api_keys SET expires_at=NULL,updated_at=now() WHERE id=$1`, g.key.Int64)
		if err != nil {
			return CodexDeviceResult{}, err
		}
		_, err = tx.Client().ExecContext(ctx, `UPDATE codex_device_sessions SET acknowledged=true,expires_at=now()+interval '24 hours' WHERE device_hash=$1`, codexHash(code))
		if err != nil {
			return CodexDeviceResult{}, err
		}
		result = CodexDeviceResult{Status: "active"}
	}
	if err = tx.Commit(); err != nil {
		return CodexDeviceResult{}, err
	}
	if ack {
		s.Keys.InvalidateAuthCacheByKey(ctx, key)
	}
	return result, nil
}

func (s *CodexDeviceService) provisionalKey(ctx context.Context, client *dbent.Client, g codexGrant, code string) (string, error) {
	if !g.key.Valid {
		keyName := "Codex Desktop"
		if want, ok := codexDeviceGroupFor(g.group); ok {
			keyName = want.keyName
		}
		k, err := s.Keys.Create(ctx, g.user.Int64, CreateAPIKeyRequest{Name: keyName, GroupID: &g.group})
		if err != nil {
			return "", err
		}
		if _, err := client.ExecContext(ctx, `UPDATE api_keys SET expires_at=$2 WHERE id=$1`, k.ID, g.expiry); err != nil {
			return "", err
		}
		if _, err := client.ExecContext(ctx, `UPDATE codex_device_sessions SET api_key_id=$2 WHERE device_hash=$1`, codexHash(code), k.ID); err != nil {
			return "", err
		}
		return k.Key, nil
	}
	rows, err := client.QueryContext(ctx, `SELECT key FROM api_keys WHERE id=$1 AND user_id=$2 AND group_id=$3 AND status='active' AND deleted_at IS NULL AND expires_at=$4 AND expires_at>now() FOR UPDATE`, g.key.Int64, g.user.Int64, g.group, g.expiry)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", err
		}
		return "", errCodexGone
	}
	var key string
	err = rows.Scan(&key)
	return key, err
}
