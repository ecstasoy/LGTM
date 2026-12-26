package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ecstasoy/LGTM/backend/internal/session"
	"github.com/ecstasoy/LGTM/backend/internal/store"
)

// Reserve the maximum number of model calls before embedding or starting SSE.
// Each structured stage can make one repair request in addition to the original.
const (
	stageCalls    = 2
	reviewCalls   = 1 + 2*stageCalls
	agentMaxSteps = 8
)

func reserveManual(c *gin.Context, d Deps, sess *session.Session, calls int) bool {
	subject := "anonymous"
	if sess != nil {
		subject = "user:" + strconv.FormatInt(sess.UserID, 10)
	}
	err := d.DailyBudget.Reserve(c.Request.Context(), subject, int64(calls))
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrDailyBudget):
		now := time.Now().UTC()
		reset := now.Truncate(24 * time.Hour).Add(24 * time.Hour)
		c.Header("Retry-After", reset.Format(http.TimeFormat))
		c.JSON(http.StatusTooManyRequests, gin.H{"code": CodeDailyBudget, "error": "daily LLM budget exhausted; resets at 00:00 UTC"})
	default:
		slog.Error("LLM budget check failed", "err", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": CodeBudgetUnavailable, "error": "daily LLM budget temporarily unavailable"})
	}
	return false
}
