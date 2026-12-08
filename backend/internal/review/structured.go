package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/ecstasoy/LGTM/backend/internal/i18n"
	"github.com/ecstasoy/LGTM/backend/internal/llm"
)

// repairPromptByLocale asks the model to answer again as bare JSON; %s is the parse error of its previous answer.
var repairPromptByLocale = map[i18n.Locale]string{
	i18n.ZH: "上一条回复无法解析为要求的 JSON（%s）。请重新回答，只输出符合上面格式要求的合法 JSON，不要 Markdown 代码块，也不要任何其他文字。",
	i18n.EN: "Your previous reply could not be parsed as the required JSON (%s). Answer again with only valid JSON in the format specified above: no Markdown code fence and no other text.",
}

// parseOrRepair parses raw and, if that fails, re-asks the model exactly once and parses its new answer the same way.
// A failed retry returns the retry's error; one log line per retry records the stage and whether it recovered.
func parseOrRepair[T any](ctx context.Context, p llm.Provider, stage string, locale i18n.Locale, req llm.Request, raw string, parse func(string) (T, error)) (T, error) {
	v, err := parse(raw)
	if err == nil {
		return v, nil
	}
	fixed, retryErr := askRepair(ctx, p, locale, req, raw, err)
	if retryErr != nil {
		retryErr = fmt.Errorf("%w; repair request: %v", err, retryErr)
	} else {
		v, retryErr = parse(fixed)
	}
	attrs := []any{"stage", stage, "recovered", retryErr == nil, "parse_err", err}
	if retryErr != nil {
		attrs = append(attrs, "retry_err", retryErr)
	}
	slog.Warn("review: stage output was not valid JSON, re-asked the model once", attrs...)
	return v, retryErr
}

// askRepair re-sends req's conversation plus the unparsable answer and its parse error, keeping model, temperature and JSON mode.
func askRepair(ctx context.Context, p llm.Provider, locale i18n.Locale, req llm.Request, raw string, parseErr error) (string, error) {
	msgs := append([]llm.Message(nil), req.Messages...)
	if len(msgs) == 0 {
		if req.System != "" {
			msgs = append(msgs, llm.Message{Role: "system", Content: req.System})
		}
		if req.User != "" {
			msgs = append(msgs, llm.Message{Role: "user", Content: req.User})
		}
	}
	if strings.TrimSpace(raw) != "" {
		msgs = append(msgs, llm.Message{Role: "assistant", Content: raw})
	}
	prompt, ok := repairPromptByLocale[locale]
	if !ok {
		prompt = repairPromptByLocale[i18n.EN]
	}
	msgs = append(msgs, llm.Message{Role: "user", Content: fmt.Sprintf(prompt, parseErr)})

	retry := req
	retry.System, retry.User, retry.Messages = "", "", msgs
	chunks, err := p.Stream(ctx, retry)
	if err != nil {
		return "", err
	}
	return collectText(chunks)
}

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
