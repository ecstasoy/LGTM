package review

import (
	"context"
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

	mu   sync.Mutex
	reqs []llm.Request
}

func (p *seqProvider) Stream(ctx context.Context, req llm.Request) (<-chan llm.Chunk, error) {
	p.mu.Lock()
	n := len(p.reqs)
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()

	ch := make(chan llm.Chunk, 2)
	if n < len(p.replies) {
		ch <- llm.Chunk{Text: p.replies[n]}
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
