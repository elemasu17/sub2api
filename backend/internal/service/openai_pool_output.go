package service

import (
	"bytes"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Count only successfully written visible text, after the downstream flush.
// Metadata, reasoning, tool arguments, keepalives and server-side token clocks
// are not user-visible output. Incomplete or oversized frames are not samples.
type poolOutputWriter struct {
	gin.ResponseWriter
	start         time.Time
	mu            sync.Mutex
	line          []byte
	skip, pending bool
	firstMS       *int64
}

func (w *poolOutputWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if err == nil && n == len(b) {
		w.inspect(b)
	}
	return n, err
}
func (w *poolOutputWriter) WriteString(s string) (int, error) {
	n, err := w.ResponseWriter.WriteString(s)
	if err == nil && n == len(s) {
		w.inspect([]byte(s))
	}
	return n, err
}
func (w *poolOutputWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *poolOutputWriter) inspect(b []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.firstMS != nil || w.pending {
		return
	}
	for len(b) > 0 {
		line, rest, done := bytes.Cut(b, []byte{'\n'})
		if len(line)+len(w.line) > 65536 {
			w.skip = true
		}
		if !w.skip {
			w.line = append(w.line, line...)
		}
		if !done {
			return
		}
		b = rest
		if !w.skip && bytes.HasPrefix(w.line, []byte("data:")) && poolHasText(bytes.TrimSpace(w.line[5:])) {
			w.pending = true
		}
		w.line = nil
		w.skip = false
		if w.pending {
			return
		}
	}
}
func poolHasText(b []byte) bool {
	if !gjson.ValidBytes(b) {
		return false
	}
	var text gjson.Result
	switch gjson.GetBytes(b, "type").String() {
	case "response.output_text.delta":
		text = gjson.GetBytes(b, "delta")
	case "content_block_delta":
		if gjson.GetBytes(b, "delta.type").String() == "text_delta" {
			text = gjson.GetBytes(b, "delta.text")
		}
	case "":
		text = gjson.GetBytes(b, "choices.0.delta.content")
	}
	return text.Type == gjson.String && text.Str != ""
}
func (w *poolOutputWriter) Flush() {
	w.ResponseWriter.Flush()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending && w.firstMS == nil {
		ms := time.Since(w.start).Milliseconds()
		w.firstMS = &ms
	}
}
func (w *poolOutputWriter) first() *int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.firstMS
}

func (w *poolOutputWriter) clearLine() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.line = nil
}
