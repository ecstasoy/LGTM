package middleware

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	RequestBodyLimit int64 = 1 << 20
	WebhookBodyLimit int64 = 25 << 20
)

// ReadBody validates the entire bounded body before a decoder or handler can act on a prefix.
func ReadBody(c *gin.Context, limit int64) ([]byte, bool) {
	writer := http.ResponseWriter(c.Writer)
	for {
		u, ok := writer.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		writer = u.Unwrap()
	}
	// The original writer exposes net/http's requestTooLarge hook through Gin.
	c.Request.Body = http.MaxBytesReader(writer, c.Request.Body, limit)
	if c.Request.ContentLength > limit {
		rejectBody(c, http.StatusRequestEntityTooLarge, "request body too large")
		return nil, false
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		rejectBody(c, status, "read request body: "+err.Error())
		return nil, false
	}
	return body, true
}

// BodyLimit runs before auth, quota accounting, and all route handlers.
func BodyLimit() gin.HandlerFunc {
	return func(c *gin.Context) {
		limit := RequestBodyLimit
		if c.Request.URL.Path == "/api/webhook/github" {
			limit = WebhookBodyLimit
		}
		original := c.Request.Body
		body, ok := ReadBody(c, limit)
		if original != nil {
			original.Close()
		}
		if !ok {
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		c.Next()
	}
}

// rejectBody prevents HTTP/1 connection reuse and interrupts any attempt to drain an unfinished upload.
func rejectBody(c *gin.Context, status int, message string) {
	if c.Request.ProtoMajor == 1 {
		c.Header("Connection", "close")
		_ = http.NewResponseController(c.Writer).SetReadDeadline(time.Now())
	}
	c.AbortWithStatusJSON(status, gin.H{"error": message})
}
