package review

import (
	"context"
	"math"
	"testing"

	"github.com/ecstasoy/LGTM/backend/internal/i18n"
	"github.com/ecstasoy/LGTM/backend/internal/prctx"
)

func TestNormalizeRisks(t *testing.T) {
	in := []Risk{
		{Severity: "HIGH", Category: " Security ", Confidence: 0.5},
		{Severity: " medium", Category: "Perf", Confidence: 1.7},
		{Severity: "critical", Category: "typo", Confidence: -0.2},
		{Severity: "", Category: "", Confidence: float32(math.NaN())},
		{Severity: "low", Category: "OTHER", Confidence: 1},
	}
	want := []struct {
		severity, category string
		confidence         float32
	}{
		// Case, spacing and range fixes; only real replacements are counted below.
		{"high", "security", 0.5},
		{"medium", "perf", 1},
		{"low", "other", 0},
		{"low", "other", 0},
		{"low", "other", 1},
	}

	sev, cat, conf := normalizeRisks(in)

	for i, w := range want {
		got := in[i]
		if got.Severity != w.severity || got.Category != w.category || got.Confidence != w.confidence {
			t.Errorf("risk %d = {%q %q %v}, want {%q %q %v}", i, got.Severity, got.Category, got.Confidence, w.severity, w.category, w.confidence)
		}
	}
	if sev != 2 || cat != 2 || conf != 3 {
		t.Errorf("replaced counts = severity %d, category %d, confidence %d; want 2, 2, 3 (case and spacing fixes are not counted)", sev, cat, conf)
	}
}

func TestNormalizeSuggestions(t *testing.T) {
	in := []Suggestion{{Type: "Bug"}, {Type: " perf "}, {Type: "refactor"}, {Type: ""}, {Type: "other"}, {Type: "CONCURRENCY"}, {Type: "Security"}, {Type: "style"}}
	want := []string{"bug", "perf", "other", "other", "other", "concurrency", "security", "style"}

	n := normalizeSuggestions(in)

	for i, w := range want {
		if in[i].Type != w {
			t.Errorf("suggestion %d type = %q, want %q", i, in[i].Type, w)
		}
	}
	if n != 2 {
		t.Errorf("replaced types = %d, want 2", n)
	}
}

func TestRisksStage_Run_NormalizesFields(t *testing.T) {
	p := &seqProvider{replies: []string{`{"risks":[{"file":"a.go","severity":"Critical","category":"Bug ","confidence":1.7,"reason":"r"}]}`}}

	ch, err := RisksStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	risks, errMsg, _ := drainRisks(t, ch)
	if errMsg != "" || len(risks) != 1 {
		t.Fatalf("risks = %+v err=%q", risks, errMsg)
	}
	if r := risks[0]; r.Severity != "low" || r.Category != "bug" || r.Confidence != 1 {
		t.Errorf("emitted risk = %+v, want severity low, category bug, confidence 1", r)
	}
}

func TestSuggestionsStage_Run_NormalizesType(t *testing.T) {
	p := &seqProvider{replies: []string{`{"suggestions":[{"file":"a.go","line":1,"type":"Refactor","title":"t","body":"b"},{"file":"a.go","line":2,"type":" Perf","title":"t","body":"b"}]}`}}

	ch, err := SuggestionsStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	sgs, errMsg, _ := drainSuggestions(t, ch)
	if errMsg != "" || len(sgs) != 2 {
		t.Fatalf("suggestions = %+v err=%q", sgs, errMsg)
	}
	if sgs[0].Type != "other" || sgs[1].Type != "perf" {
		t.Errorf("emitted types = %q, %q; want other, perf", sgs[0].Type, sgs[1].Type)
	}
}
