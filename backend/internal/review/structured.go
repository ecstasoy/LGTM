package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ecstasoy/LGTM/backend/internal/llm"
)

// collectText concatenates a stream's text chunks up to Done and returns the first chunk error.
func collectText(chunks <-chan llm.Chunk) (string, error) {
	var b strings.Builder
	for chunk := range chunks {
		if chunk.Err != nil {
			return "", chunk.Err
		}
		if chunk.Done {
			break
		}
		b.WriteString(chunk.Text)
	}
	return b.String(), nil
}

// extractJSON returns the JSON value in raw, dropping a surrounding Markdown fence and any prose outside the outermost value.
// Raw text that is already valid JSON is returned trimmed, so a fence inside a string field is never touched.
func extractJSON(raw string) string {
	s := strings.TrimSpace(raw)
	if json.Valid([]byte(s)) {
		return s
	}
	var cands []string
	if body, ok := fencedBody(s); ok {
		cands = append(cands, outermostSpans(body)...)
	}
	cands = append(cands, outermostSpans(s)...)
	for _, c := range cands {
		if json.Valid([]byte(c)) {
			return c
		}
	}
	if len(cands) > 0 {
		return cands[0]
	}
	return s
}

// fencedBody returns the text after the first ``` line up to the closing fence, or to the end when the fence is unterminated.
func fencedBody(s string) (string, bool) {
	_, rest, ok := strings.Cut(s, "```")
	if !ok {
		return "", false
	}
	if _, rest, ok = strings.Cut(rest, "\n"); !ok {
		return "", false
	}
	body, _, _ := strings.Cut(rest, "```")
	return body, true
}

// outermostSpans returns the first-'{'-to-last-'}' and first-'['-to-last-']' spans of s, earliest opener first.
func outermostSpans(s string) []string {
	var spans []string
	add := func(start int, closer byte) {
		if end := strings.LastIndexByte(s, closer); start >= 0 && end > start {
			spans = append(spans, s[start:end+1])
		}
	}
	obj, arr := strings.IndexByte(s, '{'), strings.IndexByte(s, '[')
	if arr >= 0 && (obj < 0 || arr < obj) {
		add(arr, ']')
		add(obj, '}')
	} else {
		add(obj, '}')
		add(arr, ']')
	}
	return spans
}

// parseRisks decodes the risks stage output {"risks":[...]}; a missing array is an error, an empty one is not.
func parseRisks(raw string) ([]Risk, error) {
	var parsed struct {
		Risks *[]Risk `json:"risks"`
	}
	if err := json.Unmarshal([]byte(extractJSON(raw)), &parsed); err != nil {
		return nil, fmt.Errorf("parse risks JSON: %w", err)
	}
	if parsed.Risks == nil {
		return nil, errors.New("parse risks JSON: missing risks array")
	}
	return *parsed.Risks, nil
}

// parseSuggestions decodes the suggestions stage output {"suggestions":[...]}; a missing array is an error, an empty one is not.
func parseSuggestions(raw string) ([]Suggestion, error) {
	var parsed struct {
		Suggestions *[]Suggestion `json:"suggestions"`
	}
	if err := json.Unmarshal([]byte(extractJSON(raw)), &parsed); err != nil {
		return nil, fmt.Errorf("parse suggestions JSON: %w", err)
	}
	if parsed.Suggestions == nil {
		return nil, errors.New("parse suggestions JSON: missing suggestions array")
	}
	return *parsed.Suggestions, nil
}
