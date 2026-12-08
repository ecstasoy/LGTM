package review

import (
	"log/slog"
	"math"
	"slices"
	"strings"
)

var (
	riskSeverities  = []string{"high", "medium", "low"}
	riskCategories  = []string{"bug", "security", "perf", "style", "concurrency", "breaking", "other"}
	suggestionTypes = []string{"bug", "style", "perf", "security", "concurrency", "other"}
)

// normalizeRisks rewrites out-of-range severity, category and confidence in place and returns how many of each it replaced.
func normalizeRisks(rs []Risk) (severity, category, confidence int) {
	for i := range rs {
		r := &rs[i]
		var replaced bool
		if r.Severity, replaced = canonicalEnum(r.Severity, riskSeverities, "low"); replaced {
			severity++
		}
		if r.Category, replaced = canonicalEnum(r.Category, riskCategories, "other"); replaced {
			category++
		}
		if c := clampUnit(r.Confidence); c != r.Confidence { // NaN != NaN, so NaN is counted too.
			r.Confidence = c
			confidence++
		}
	}
	if severity+category+confidence > 0 {
		slog.Warn("review: normalized out-of-range values", "stage", "risks", "severity", severity, "category", category, "confidence", confidence)
	}
	return severity, category, confidence
}

// normalizeSuggestions rewrites out-of-range types to "other" in place and returns how many it replaced.
func normalizeSuggestions(sgs []Suggestion) (typ int) {
	for i := range sgs {
		var replaced bool
		if sgs[i].Type, replaced = canonicalEnum(sgs[i].Type, suggestionTypes, "other"); replaced {
			typ++
		}
	}
	if typ > 0 {
		slog.Warn("review: normalized out-of-range values", "stage", "suggestions", "type", typ)
	}
	return typ
}

// canonicalEnum returns v trimmed and lower-cased when that is in allowed, else fallback with replaced set.
func canonicalEnum(v string, allowed []string, fallback string) (canon string, replaced bool) {
	c := strings.ToLower(strings.TrimSpace(v))
	if slices.Contains(allowed, c) {
		return c, false
	}
	return fallback, true
}

// clampUnit clamps c to [0, 1] and maps NaN to 0.
func clampUnit(c float32) float32 {
	switch {
	case math.IsNaN(float64(c)) || c < 0:
		return 0
	case c > 1:
		return 1
	}
	return c
}
