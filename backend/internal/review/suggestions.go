package review

import (
	"context"
	"fmt"
	"strings"

	"github.com/ecstasoy/LGTM/backend/internal/i18n"
	"github.com/ecstasoy/LGTM/backend/internal/llm"
	"github.com/ecstasoy/LGTM/backend/internal/prctx"
	"github.com/ecstasoy/LGTM/backend/internal/prompts"
)

// Patch 一条建议附带的代码改写片段（可选）。
type Patch struct {
	Lang   string `json:"lang"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// Suggestion is one item of the suggestions_done payload: title is the summary, body the detail, patch an optional rewrite.
type Suggestion struct {
	File        string `json:"file"`
	Line        int    `json:"line"`
	StartLine   int    `json:"start_line,omitempty"`   // First line of a multi-line range ending at Line; 0 means Line alone.
	OutsideDiff bool   `json:"outside_diff,omitempty"` // Line is not a new-side diff line, so GitHub cannot attach it inline.
	Type        string `json:"type"`                   // bug | style | perf | security | concurrency | other (normalizeSuggestions fallback)
	Title       string `json:"title"`
	Body        string `json:"body"`
	Patch       *Patch `json:"patch,omitempty"`
}

// suggestionsSystemByLocale carries the persona and the output-format instruction; the stage template carries the task.
// The EN entry spells out "in English" explicitly: suggestions has free-text title/body fields (unlike risks'
// single "reason" field), and without this it is the stage most likely to still answer in Chinese.
var suggestionsSystemByLocale = map[i18n.Locale]string{
	i18n.ZH: "你是一位 code reviewer，仅按要求输出严格 JSON。",
	i18n.EN: "You are a code reviewer. Emit strict JSON exactly as specified, nothing else. Write every string field in English.",
}

// SuggestionsStage renders suggestions.<locale>.tmpl, parses the JSON answer (re-asking once if needed), normalizes and anchors it, and emits one suggestions_done.
type SuggestionsStage struct {
	Model       string
	Temperature float32
	Locale      i18n.Locale // Output language; a zero value fails template/system lookup, so callers must set it explicitly.
}

func (SuggestionsStage) Name() string { return "suggestions" }

func (s SuggestionsStage) Run(ctx context.Context, c prctx.Context, p llm.Provider) (<-chan Event, error) {
	tmpl, err := prompts.ParseFor("suggestions", s.Locale)
	if err != nil {
		return nil, fmt.Errorf("suggestions: load template: %w", err)
	}
	var buf strings.Builder
	if err := tmpl.Execute(&buf, c); err != nil {
		return nil, fmt.Errorf("suggestions: render template: %w", err)
	}

	req := llm.Request{
		System:      suggestionsSystemByLocale[s.Locale],
		User:        buf.String(),
		Model:       s.Model,
		Temperature: s.Temperature,
		JSONSchema:  &llm.Schema{Name: "suggestions"}, // Switches the provider to json_object mode.
	}
	chunks, err := p.Stream(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("suggestions: stream: %w", err)
	}

	events := make(chan Event, 4)
	go func() {
		defer close(events)

		raw, err := collectText(chunks)
		if err != nil {
			emit(events, "error", map[string]string{"stage": "suggestions", "message": err.Error()})
			return
		}
		sgs, err := parseOrRepair(ctx, p, "suggestions", s.Locale, req, raw, parseSuggestions)
		if err != nil {
			emit(events, "error", map[string]string{"stage": "suggestions", "message": err.Error()})
			return
		}

		normalizeSuggestions(sgs)
		anchored := AnchorSuggestions(sgs, c.L2Files)
		select {
		case <-ctx.Done():
			return
		case events <- buildEvent("suggestions_done", anchored):
		}
		emit(events, "done", map[string]string{"stage": "suggestions"})
	}()
	return events, nil
}
