package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type CodexDeviceHandler struct{ device service.CodexDeviceService }

func newCodexDeviceHandler(auth *AuthHandler, keys *APIKeyHandler) *CodexDeviceHandler {
	if auth == nil || auth.authService == nil || keys == nil {
		return nil
	}
	return &CodexDeviceHandler{device: service.CodexDeviceService{DB: auth.authService.EntClient(), Keys: keys.apiKeyService}}
}

func CodexDeviceEnabled(c *gin.Context) bool {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	if os.Getenv("CODEX_DEVICE_ENABLED") != "true" {
		response.NotFound(c, "Pairing unavailable")
		return false
	}
	return true
}

func (h *CodexDeviceHandler) Start(c *gin.Context) {
	if !CodexDeviceEnabled(c) {
		return
	}
	if _, ok := codexDeviceInput(c, ""); !ok {
		return
	}
	out, err := h.device.Start(c.Request.Context(), c.Query("groups") == "1")
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, out)
}

func (h *CodexDeviceHandler) Approve(c *gin.Context) {
	if !CodexDeviceEnabled(c) {
		return
	}
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "Login required")
		return
	}
	code, groupID, ok := codexApprovalInput(c)
	if !ok {
		return
	}
	if err := h.device.Approve(c.Request.Context(), code, subject.UserID, groupID); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"status": "approved"})
}

func (h *CodexDeviceHandler) Token(c *gin.Context)       { h.exchange(c, false) }
func (h *CodexDeviceHandler) Acknowledge(c *gin.Context) { h.exchange(c, true) }

func (h *CodexDeviceHandler) exchange(c *gin.Context, ack bool) {
	if !CodexDeviceEnabled(c) {
		return
	}
	code, ok := codexDeviceInput(c, "device_code")
	if !ok {
		return
	}
	out, err := h.device.Exchange(c.Request.Context(), code, ack)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, out)
}

func codexApprovalInput(c *gin.Context) (string, int64, bool) {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1024))
	code, groupID, err := readCodexApproval(decoder)
	if err != nil {
		response.BadRequest(c, "Invalid device approval")
		return "", 0, false
	}
	return code, groupID, true
}

func readCodexApproval(d *json.Decoder) (string, int64, error) {
	d.UseNumber()
	open, err := d.Token()
	if err != nil || open != json.Delim('{') {
		return "", 0, errInvalidApproval
	}
	var code string
	group := service.CodexLegacyGroupID
	seenGroup := false
	for d.More() {
		field, err := d.Token()
		if err != nil {
			return "", 0, err
		}
		value, err := d.Token()
		if err != nil {
			return "", 0, err
		}
		switch field {
		case "user_code":
			s, ok := value.(string)
			if !ok || s == "" || code != "" {
				return "", 0, errInvalidApproval
			}
			code = s
		case "group_id":
			n, ok := value.(json.Number)
			if !ok || seenGroup {
				return "", 0, errInvalidApproval
			}
			group, err = n.Int64()
			if err != nil {
				return "", 0, err
			}
			seenGroup = true
		default:
			return "", 0, errInvalidApproval
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || code == "" {
		return "", 0, errInvalidApproval
	}
	if _, err := d.Token(); err != io.EOF {
		return "", 0, errInvalidApproval
	}
	return code, group, nil
}

var errInvalidApproval = errors.New("invalid device approval")

func codexDeviceInput(c *gin.Context, field string) (string, bool) {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1024))
	open, err := decoder.Token()
	valid := err == nil && open == json.Delim('{')
	var value string
	if valid && field != "" {
		name, err := decoder.Token()
		valid = err == nil && name == field && decoder.Decode(&value) == nil && value != ""
	}
	if valid {
		closeToken, err := decoder.Token()
		valid = err == nil && closeToken == json.Delim('}')
	}
	if valid {
		_, err := decoder.Token()
		valid = err == io.EOF
	}
	if !valid {
		response.BadRequest(c, "Invalid device request")
	}
	return value, valid
}
