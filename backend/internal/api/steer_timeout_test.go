package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecstasoy/LGTM/backend/internal/llm"
	"github.com/ecstasoy/LGTM/backend/internal/memory"
	"github.com/ecstasoy/LGTM/backend/internal/store"
)

// upstreamIdleTransport returns a partial SSE response followed by a byte-idle error.
type upstreamIdleTransport struct{ callerErr chan error }

func (p upstreamIdleTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	reader, writer := io.Pipe()
	go func() {
		io.WriteString(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"partial answer\"}}]}\n\n")
		time.Sleep(30 * time.Millisecond)
		p.callerErr <- r.Context().Err()
		writer.CloseWithError(fmt.Errorf("stream idle timeout: %w", context.DeadlineExceeded))
	}()
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: reader, Request: r}, nil
}

type appendCountingMemory struct {
	memory.SessionStore
	calls atomic.Int32
}

func (m *appendCountingMemory) Append(ctx context.Context, id string, turn memory.Turn) error {
	m.calls.Add(1)
	return m.SessionStore.Append(ctx, id, turn)
}

func TestSteerUpstreamIdleTimeoutDoesNotCompletePartialAnswer(t *testing.T) {
	s := newTestStore(t)
	id := seedSteerReview(t, s)
	cache := store.NewMemoryCache(time.Minute)
	defer cache.Close()
	mem := &appendCountingMemory{SessionStore: memory.NewCacheSessionStore(cache, 0, 0)}
	callerErr := make(chan error, 1)
	provider := llm.NewOpenAIProvider("http://upstream.invalid", "", "")
	provider.HTTPClient = &http.Client{Transport: upstreamIdleTransport{callerErr}}
	srv := startTestServer(t, Deps{Store: s, Memory: mem, Provider: provider, reviewTimeout: 3 * time.Second})
	_, body := postJSON(t, srv, "/api/review/"+id+"/steer", map[string]string{"mode": "agent", "text": "check"})
	if err := <-callerErr; err != nil {
		t.Fatalf("outer context canceled: %v", err)
	}
	if !strings.Contains(body, "event: agent_text_delta") {
		t.Fatal("partial text never streamed")
	}
	if !strings.Contains(body, "event: error") || !strings.Contains(body, "event: done") {
		t.Errorf("missing timeout frames: %s", body)
	}
	if strings.Contains(body, "event: agent_reply") || strings.Contains(body, "Agent 完成") {
		t.Errorf("timeout reported as complete: %s", body)
	}
	if mem.calls.Load() != 0 {
		t.Errorf("Memory.Append invoked %d times", mem.calls.Load())
	}
	turns, err := mem.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 0 {
		t.Errorf("partial output persisted as success memory: %+v", turns)
	}
}
