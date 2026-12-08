package review

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ecstasoy/LGTM/backend/internal/i18n"
	"github.com/ecstasoy/LGTM/backend/internal/llm"
	"github.com/ecstasoy/LGTM/backend/internal/prctx"
)

// seqProvider answers the n-th Stream call with replies[n] verbatim and records every request.
type seqProvider struct {
	replies []string
	errs    []error // errs[n], when non-nil, fails the n-th Stream call synchronously
	midErrs []error // midErrs[n], when non-nil, is sent as a chunk error after the n-th reply text

	mu   sync.Mutex
	reqs []llm.Request
}

func (p *seqProvider) Stream(ctx context.Context, req llm.Request) (<-chan llm.Chunk, error) {
	p.mu.Lock()
	n := len(p.reqs)
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	if n < len(p.errs) && p.errs[n] != nil {
		return nil, p.errs[n]
	}

	ch := make(chan llm.Chunk, 3)
	if n < len(p.replies) {
		ch <- llm.Chunk{Text: p.replies[n]}
	}
	if n < len(p.midErrs) && p.midErrs[n] != nil {
		ch <- llm.Chunk{Err: p.midErrs[n]}
	}
	ch <- llm.Chunk{Done: true}
	close(ch)
	return ch, nil
}

func (p *seqProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reqs)
}

func (p *seqProvider) request(i int) llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reqs[i]
}

const validRisksJSON = `{"risks":[{"file":"main.go","line":42,"severity":"high","category":"bug","confidence":0.95,"reason":"nil deref"}]}`

const validSuggestionsJSON = `{"suggestions":[{"file":"util.go","line":10,"type":"style","title":"Rename x","body":"idx reads better"}]}`

func TestExtractJSON(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"plain object", `{"a":1}`, `{"a":1}`},
		{"json fence", "```json\n{\"a\":1}\n```", `{"a":1}`},
		{"bare fence", "```\n{\"a\":1}\n```\n", `{"a":1}`},
		{"prose around", "Here you go:\n{\"a\":{\"b\":2}}\nHope this helps.", `{"a":{"b":2}}`},
		{"prose and fence", "Sure.\n```json\n{\"a\":1}\n```\nDone.", `{"a":1}`},
		{"top-level array", "result: [1,2] ok", `[1,2]`},
		{"no JSON value", "  not json at all  ", "not json at all"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractJSON(tc.in); got != tc.want {
				t.Errorf("extractJSON(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRisksStage_Run_FencedJSON(t *testing.T) {
	p := &seqProvider{replies: []string{"```json\n" + validRisksJSON + "\n```"}}

	ch, err := RisksStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	risks, errMsg, doneSeen := drainRisks(t, ch)
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if !doneSeen || len(risks) != 1 || risks[0].File != "main.go" {
		t.Fatalf("risks = %+v done=%v, want one main.go risk and done", risks, doneSeen)
	}
	if n := p.calls(); n != 1 {
		t.Errorf("LLM calls = %d, want 1 (fence stripping needs no retry)", n)
	}
}

func TestSuggestionsStage_Run_ProseAroundJSON(t *testing.T) {
	p := &seqProvider{replies: []string{"Here are my suggestions:\n" + validSuggestionsJSON + "\nLet me know if you need more."}}

	ch, err := SuggestionsStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	sgs, errMsg, doneSeen := drainSuggestions(t, ch)
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if !doneSeen || len(sgs) != 1 || sgs[0].File != "util.go" {
		t.Fatalf("suggestions = %+v done=%v, want one util.go suggestion and done", sgs, doneSeen)
	}
	if n := p.calls(); n != 1 {
		t.Errorf("LLM calls = %d, want 1 (prose stripping needs no retry)", n)
	}
}

// TestRisksStage_Run_ProseAroundFencedJSON covers prose outside a fence in the risks stage too.
func TestRisksStage_Run_ProseAroundFencedJSON(t *testing.T) {
	p := &seqProvider{replies: []string{"I found one risk.\n```json\n" + validRisksJSON + "\n```\nThat is all."}}

	ch, err := RisksStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	risks, errMsg, _ := drainRisks(t, ch)
	if errMsg != "" || len(risks) != 1 {
		t.Fatalf("risks = %+v err=%q, want one risk", risks, errMsg)
	}
	if !strings.Contains(risks[0].Reason, "nil deref") {
		t.Errorf("reason = %q", risks[0].Reason)
	}
}

func TestRisksStage_Run_RepairRecovers(t *testing.T) {
	p := &seqProvider{replies: []string{"not json at all", validRisksJSON}}

	ch, err := RisksStage{Locale: i18n.EN, Model: "m", Temperature: 0.2}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	risks, errMsg, doneSeen := drainRisks(t, ch)
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if !doneSeen || len(risks) != 1 || risks[0].File != "main.go" {
		t.Fatalf("risks = %+v done=%v, want the repaired risk and done", risks, doneSeen)
	}
	if n := p.calls(); n != 2 {
		t.Fatalf("LLM calls = %d, want exactly 2 (one repair)", n)
	}

	first, retry := p.request(0), p.request(1)
	if retry.JSONSchema == nil || retry.Model != "m" || retry.Temperature != 0.2 {
		t.Errorf("retry lost JSON mode, model or temperature: %+v", retry)
	}
	msgs := retry.Messages
	if len(msgs) != 4 {
		t.Fatalf("retry messages = %d, want system, user, assistant, user", len(msgs))
	}
	if msgs[0].Role != "system" || msgs[0].Content != first.System {
		t.Errorf("msgs[0] = %+v, want the original system prompt", msgs[0])
	}
	if msgs[1].Role != "user" || msgs[1].Content != first.User {
		t.Errorf("msgs[1] should be the original user prompt")
	}
	if msgs[2].Role != "assistant" || msgs[2].Content != "not json at all" {
		t.Errorf("msgs[2] = %+v, want the raw first answer", msgs[2])
	}
	if msgs[3].Role != "user" || !strings.Contains(msgs[3].Content, "invalid character") || !strings.Contains(msgs[3].Content, "JSON") {
		t.Errorf("msgs[3] = %q, want a repair request quoting the parse error", msgs[3].Content)
	}
}

func TestSuggestionsStage_Run_RepairRecovers(t *testing.T) {
	p := &seqProvider{replies: []string{`{"suggestions":[{"file":"util.go",`, validSuggestionsJSON}}

	ch, err := SuggestionsStage{Locale: i18n.ZH}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	sgs, errMsg, doneSeen := drainSuggestions(t, ch)
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if !doneSeen || len(sgs) != 1 {
		t.Fatalf("suggestions = %+v done=%v, want the repaired suggestion and done", sgs, doneSeen)
	}
	if n := p.calls(); n != 2 {
		t.Errorf("LLM calls = %d, want exactly 2 (one repair)", n)
	}
}

// TestSuggestionsStage_Run_MissingArrayRepairs treats a well-formed answer without the required array as a shape error worth one retry.
func TestSuggestionsStage_Run_MissingArrayRepairs(t *testing.T) {
	p := &seqProvider{replies: []string{`{}`, validSuggestionsJSON}}

	ch, err := SuggestionsStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	sgs, errMsg, _ := drainSuggestions(t, ch)
	if errMsg != "" || len(sgs) != 1 {
		t.Fatalf("suggestions = %+v err=%q, want one repaired suggestion", sgs, errMsg)
	}
	if n := p.calls(); n != 2 {
		t.Errorf("LLM calls = %d, want 2", n)
	}
}

// TestRisksStage_Run_RepairSkipsEmptyAnswer never sends an empty assistant message, which chat APIs reject.
func TestRisksStage_Run_RepairSkipsEmptyAnswer(t *testing.T) {
	p := &seqProvider{replies: []string{"", validRisksJSON}}

	ch, err := RisksStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, errMsg, _ := drainRisks(t, ch); errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if n := p.calls(); n != 2 {
		t.Fatalf("LLM calls = %d, want 2", n)
	}
	for _, m := range p.request(1).Messages {
		if m.Role == "assistant" {
			t.Errorf("retry carries an assistant message for an empty answer: %+v", m)
		}
	}
}

func TestRisksStage_Run_RepairFailsAfterOneRetry(t *testing.T) {
	p := &seqProvider{replies: []string{"nope", "still nope", validRisksJSON}}

	ch, err := RisksStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	_, errMsg, doneSeen := drainRisks(t, ch)
	if !strings.Contains(errMsg, "parse risks JSON") {
		t.Errorf("error = %q, want a parse risks JSON error", errMsg)
	}
	if doneSeen {
		t.Error("a failed repair must not emit done")
	}
	if n := p.calls(); n != 2 {
		t.Errorf("LLM calls = %d, want exactly 2 (one retry, no more)", n)
	}
}

func TestSuggestionsStage_Run_RepairFailsAfterOneRetry(t *testing.T) {
	p := &seqProvider{replies: []string{"nope", `{"other":[]}`, validSuggestionsJSON}}

	ch, err := SuggestionsStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	_, errMsg, doneSeen := drainSuggestions(t, ch)
	if !strings.Contains(errMsg, "missing suggestions array") {
		t.Errorf("error = %q, want the second answer's parse error", errMsg)
	}
	if doneSeen {
		t.Error("a failed repair must not emit done")
	}
	if n := p.calls(); n != 2 {
		t.Errorf("LLM calls = %d, want exactly 2 (one retry, no more)", n)
	}
}

func TestRisksStage_Run_RepairRequestFails(t *testing.T) {
	p := &seqProvider{replies: []string{"nope"}, errs: []error{nil, errors.New("connection reset")}}

	ch, err := RisksStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	_, errMsg, doneSeen := drainRisks(t, ch)
	if !strings.Contains(errMsg, "parse risks JSON") || !strings.Contains(errMsg, "connection reset") {
		t.Errorf("error = %q, want the parse error plus the repair failure", errMsg)
	}
	if doneSeen {
		t.Error("a failed repair must not emit done")
	}
	if n := p.calls(); n != 2 {
		t.Errorf("LLM calls = %d, want 2", n)
	}
}

func TestSuggestionsStage_Run_RepairStreamErrorsMidway(t *testing.T) {
	p := &seqProvider{replies: []string{"nope", `{"suggestions":[`}, midErrs: []error{nil, errors.New("stream reset")}}

	ch, err := SuggestionsStage{Locale: i18n.EN}.Run(context.Background(), prctx.Context{L1Meta: "test"}, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	_, errMsg, doneSeen := drainSuggestions(t, ch)
	if !strings.Contains(errMsg, "parse suggestions JSON") || !strings.Contains(errMsg, "stream reset") {
		t.Errorf("error = %q, want the parse error plus the repair stream error", errMsg)
	}
	if doneSeen {
		t.Error("a failed repair must not emit done")
	}
	if n := p.calls(); n != 2 {
		t.Errorf("LLM calls = %d, want 2", n)
	}
}
