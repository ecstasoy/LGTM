package middleware

import (
	"bytes"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
)

const (
	RequestBodyLimit int64 = 1 << 20
	WebhookBodyLimit int64 = 25 << 20
)

// ReadBody validates the entire bounded body before a decoder or handler can act on a prefix.
func ReadBody(c *gin.Context, limit int64) ([]byte, bool) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
	if c.Request.ContentLength > limit {
		c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large"})
		return nil, false
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		c.AbortWithStatusJSON(status, gin.H{"error": "read request body: " + err.Error()})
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
