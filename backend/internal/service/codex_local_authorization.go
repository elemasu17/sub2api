package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type CodexLocalRequest struct {
	GroupID     int64  `json:"group_id"`
	RedirectURI string `json:"redirect_uri"`
	State       string `json:"state"`
	Challenge   string `json:"code_challenge"`
	Method      string `json:"code_challenge_method"`
}

type CodexLocalStart struct {
	UserCode  string `json:"user_code"`
	ExpiresIn int    `json:"expires_in"`
}

type CodexLocalExchangeRequest struct {
	Code        string `json:"code"`
	Verifier    string `json:"code_verifier"`
	RedirectURI string `json:"redirect_uri"`
}

type CodexLocalExchange struct {
	CodexDeviceStart
	GroupID int64 `json:"group_id"`
}

func localToken32(s string) bool {
	if len(s) != 43 {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(raw) == 32 && base64.RawURLEncoding.EncodeToString(raw) == s
}

func validLocalRedirect(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port >= 1024 && port <= 65535 && s == fmt.Sprintf("http://127.0.0.1:%d/codex/callback", port)
}

func validLocalVerifier(s string) bool {
	return len(s) >= 43 && len(s) <= 128 && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~") == ""
}

func (s *CodexDeviceService) StartLocal(ctx context.Context, req CodexLocalRequest) (CodexLocalStart, error) {
	if codexDeviceGroupName(req.GroupID) == "" || !validLocalRedirect(req.RedirectURI) || !localToken32(req.State) || req.Method != "S256" || !localToken32(req.Challenge) {
		return CodexLocalStart{}, infraerrors.New(http.StatusBadRequest, "CODEX_LOCAL_INVALID", "Invalid loopback authorization request")
	}
	pair, err := newCodexCodes()
	if err != nil {
		return CodexLocalStart{}, err
	}
	if err := s.cleanupDeviceGrants(ctx); err != nil {
		return CodexLocalStart{}, err
	}
	_, err = s.DB.ExecContext(ctx, `WITH expired AS (
	    SELECT user_code_hash FROM codex_local_authorizations WHERE expires_at<=now() ORDER BY expires_at LIMIT 100 FOR UPDATE SKIP LOCKED
	), removed AS (DELETE FROM codex_local_authorizations WHERE user_code_hash IN (SELECT user_code_hash FROM expired))
	INSERT INTO codex_local_authorizations(user_code_hash,group_id,redirect_uri,client_state,pkce_challenge,expires_at)
	VALUES ($1,$2,$3,$4,$5,now()+$6*interval '1 second')`, codexHash(pair.UserCode), req.GroupID, req.RedirectURI, req.State, req.Challenge, codexSessionSeconds)
	return CodexLocalStart{UserCode: pair.UserCode, ExpiresIn: codexSessionSeconds}, err
}

func (s *CodexDeviceService) ApproveLocal(ctx context.Context, userCode string, uid, group int64) (string, error) {
	if !codexUserCode.MatchString(userCode) || uid <= 0 {
		return "", errCodexGone
	}
	u, err := s.eligible(ctx, uid, group)
	if err != nil {
		return "", err
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	code := base64.RawURLEncoding.EncodeToString(random[:])
	rows, err := s.DB.QueryContext(ctx, `UPDATE codex_local_authorizations
	SET user_id=$2,token_version=$3,code_hash=$4,expires_at=LEAST(expires_at,now()+interval '90 seconds')
	WHERE user_code_hash=$1 AND group_id=$5 AND expires_at>now() AND code_hash IS NULL
	RETURNING redirect_uri,client_state`, codexHash(userCode), uid, resolvedTokenVersion(u), codexHash(code), group)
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
	var redirect, state string
	if err := rows.Scan(&redirect, &state); err != nil {
		return "", err
	}
	if !validLocalRedirect(redirect) || !localToken32(state) {
		return "", errors.New("invalid stored local authorization")
	}
	return redirect + "?" + url.Values{"code": {code}, "state": {state}}.Encode(), nil
}

func (s *CodexDeviceService) ExchangeLocal(ctx context.Context, req CodexLocalExchangeRequest) (CodexLocalExchange, error) {
	var out CodexLocalExchange
	if !localToken32(req.Code) || !validLocalVerifier(req.Verifier) || !validLocalRedirect(req.RedirectURI) {
		return out, errCodexGone
	}
	tx, err := s.DB.Tx(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	// Consumption and creation of the authorized device must commit together.
	rows, err := tx.Client().QueryContext(ctx, `DELETE FROM codex_local_authorizations
	WHERE code_hash=$1 AND pkce_challenge=$2 AND redirect_uri=$3 AND user_id IS NOT NULL AND expires_at>now()
	RETURNING user_id,token_version,group_id`, codexHash(req.Code), base64.RawURLEncoding.EncodeToString(codexHash(req.Verifier)), req.RedirectURI)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return out, err
		}
		return out, errCodexGone
	}
	var uid, version, group int64
	if err := rows.Scan(&uid, &version, &group); err != nil {
		return out, err
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	u, err := s.eligible(ctx, uid, group)
	if err != nil {
		return out, err
	}
	if resolvedTokenVersion(u) != version {
		return out, errCodexGone
	}
	device, err := newCodexCodes()
	if err != nil {
		return out, err
	}
	_, err = tx.Client().ExecContext(ctx, `INSERT INTO codex_device_sessions(device_hash,user_code_hash,expires_at,group_id,user_id,token_version)
	VALUES ($1,$2,now()+$3*interval '1 second',$4,$5,$6)`, codexHash(device.DeviceCode), codexHash(device.UserCode), device.ExpiresIn, group, uid, version)
	if err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, err
	}
	return CodexLocalExchange{device, group}, nil
}
