package handler

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func codexLocalJSON(c *gin.Context, target any) bool {
	contentType, _, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if contentType == "application/json" {
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 2048))
		decoder.DisallowUnknownFields()
		var extra json.RawMessage
		if decoder.Decode(target) == nil && decoder.Decode(&extra) == io.EOF {
			return true
		}
	}
	response.BadRequest(c, "Invalid local authorization request")
	return false
}

func (h *CodexDeviceHandler) StartLocal(c *gin.Context) {
	if !CodexDeviceEnabled(c) {
		return
	}
	var input service.CodexLocalRequest
	if !codexLocalJSON(c, &input) {
		return
	}
	out, err := h.device.StartLocal(c.Request.Context(), input)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, out)
}
func (h *CodexDeviceHandler) ApproveLocal(c *gin.Context) {
	if !CodexDeviceEnabled(c) {
		return
	}
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "Login required")
		return
	}
	code, group, ok := codexGroupInput(c, true)
	if !ok {
		return
	}
	redirect, err := h.device.ApproveLocal(c.Request.Context(), code, subject.UserID, group)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"redirect_uri": redirect})
}
func (h *CodexDeviceHandler) ExchangeLocal(c *gin.Context) {
	if !CodexDeviceEnabled(c) {
		return
	}
	var input service.CodexLocalExchangeRequest
	if !codexLocalJSON(c, &input) {
		return
	}
	out, err := h.device.ExchangeLocal(c.Request.Context(), input)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, out)
}
