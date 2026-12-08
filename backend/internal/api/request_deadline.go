package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	reviewTimeout   = 5 * time.Minute
	sseWriteTimeout = 30 * time.Second
)

// beginReview bounds every phase, including work before the first SSE frame.
func beginReview(c *gin.Context, d Deps) (context.Context, func()) {
	timeout := d.reviewTimeout
	if timeout <= 0 {
		timeout = reviewTimeout
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
	c.Request = c.Request.WithContext(ctx)
	writeTimeout := d.sseWriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = sseWriteTimeout
	}
	w := &streamWriter{ResponseWriter: c.Writer, cancel: cancel, timeout: writeTimeout}
	c.Writer = w
	w.fail(w.controller().SetWriteDeadline(time.Time{}))
	return ctx, func() {
		if !w.terminal && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if c.Writer.Header().Get("Content-Type") == "text/event-stream" {
				writeSSE(c.Writer, "error", gin.H{"message": ctx.Err().Error()})
				writeSSE(c.Writer, "done", gin.H{})
				c.Writer.Flush()
			} else if !c.Writer.Written() {
				c.JSON(http.StatusGatewayTimeout, gin.H{"error": ctx.Err().Error()})
			}
		}
		cancel()
	}
}

// streamWriter keeps Gin bookkeeping while bypassing its error-discarding Flush.
type streamWriter struct {
	gin.ResponseWriter
	cancel   context.CancelFunc
	timeout  time.Duration
	err      error
	terminal bool
}

func (w *streamWriter) controller() *http.ResponseController {
	underlying := http.ResponseWriter(w.ResponseWriter)
	for {
		u, ok := underlying.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		underlying = u.Unwrap()
	}
	return http.NewResponseController(underlying)
}

func (w *streamWriter) before() bool {
	if w.err != nil {
		return false
	}
	// Replace the server's lifetime deadline before every actual write or flush.
	w.fail(w.controller().SetWriteDeadline(time.Now().Add(w.timeout)))
	return w.err == nil
}

func (w *streamWriter) after() {
	if w.Header().Get("Content-Type") == "text/event-stream" {
		w.fail(w.controller().SetWriteDeadline(time.Time{}))
	}
}

func (w *streamWriter) fail(err error) {
	if err != nil && !errors.Is(err, http.ErrNotSupported) && w.err == nil {
		w.err = err
		w.cancel()
	}
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if !w.before() {
		return 0, w.err
	}
	n, err := w.ResponseWriter.Write(p)
	w.fail(err)
	w.after()
	return n, err
}

func (w *streamWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func (w *streamWriter) Flush() {
	if !w.before() {
		return
	}
	w.ResponseWriter.WriteHeaderNow()
	w.fail(w.controller().Flush())
	w.after()
}

func (w *streamWriter) markTerminal() { w.terminal = true }
