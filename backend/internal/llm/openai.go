package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// OpenAIProvider calls an OpenAI-compatible /v1/chat/completions endpoint
type OpenAIProvider struct {
	BaseURL string
	APIKey  string
	Model   string

	HTTPClient    *http.Client // nil uses the bounded default transport
	streamTimeout time.Duration
	idleTimeout   time.Duration

	// wait sleeps between retry attempts; nil means a context-aware timer. Swapped in tests.
	wait func(ctx context.Context, d time.Duration) error
}

// NewOpenAIProvider constructor
func NewOpenAIProvider(baseURL, apiKey, model string) *OpenAIProvider {
	return &OpenAIProvider{BaseURL: baseURL, APIKey: apiKey, Model: model}
}

// Stream starts a chat completion with stream=true and pushes SSE deltas.
// Supports function calling: non-empty Request.Tools are sent to the API,
// and fully accumulated tool_calls are emitted as one Chunk{ToolCalls: [...]} before the Done frame.
func (p *OpenAIProvider) Stream(ctx context.Context, req Request) (<-chan Chunk, error) {
	parent := ctx
	timeout := p.streamTimeout
	if timeout <= 0 {
		timeout = streamCallTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	body, err := buildRequestBody(req, p.Model)
	if err != nil {
		cancel()
		return nil, err
	}

	client := p.HTTPClient
	if client == nil {
		client = defaultStreamingClient
	}
	resp, streamCtx, err := p.connect(ctx, client, body)
	if err != nil {
		cancel()
		return nil, err
	}

	ch := make(chan Chunk, 16)
	go func() {
		defer cancel()
		defer close(ch)
		defer resp.Body.Close()
		// Keep terminal errors observable when our own deadline fires but the caller is alive.
		scanSSE(streamCtx, resp.Body, ch)
		if streamCtx.Err() != nil {
			if parent.Err() == nil {
				terminal := Chunk{Err: context.Cause(streamCtx)}
				select {
				case ch <- terminal:
				default:
					// Discard one queued delta on timeout to reserve space for the terminal error.
					select {
					case <-ch:
					default:
					}
					ch <- terminal
				}
			}
		}
	}()
	return ch, nil
}

// responseHeaderTimeout bounds how long a chat completion may take to start streaming.
const (
	responseHeaderTimeout = 60 * time.Second
	streamCallTimeout     = 5 * time.Minute
	streamIdleTimeout     = 60 * time.Second
)

var defaultStreamingClient = newStreamingClient(responseHeaderTimeout)

// newStreamingClient times out waiting for response headers but never caps the body; http.Client.Timeout would cut long streams.
func newStreamingClient(headerTimeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = headerTimeout
	tr.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = 10 * time.Second
	return &http.Client{Transport: tr}
}

const (
	maxAttempts   = 3
	backoffBase   = 500 * time.Millisecond
	maxRetryAfter = 30 * time.Second
)

// connect posts the request until it gets a 200, retrying transient statuses; a stream that has started is never retried.
func (p *OpenAIProvider) connect(ctx context.Context, client *http.Client, body []byte) (*http.Response, context.Context, error) {
	endpoint := strings.TrimRight(p.BaseURL, "/") + "/v1/chat/completions"
	for attempt := 1; ; attempt++ {
		attemptCtx, attemptCancel := context.WithCancelCause(ctx)
		httpReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			attemptCancel(nil)
			return nil, nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+p.APIKey)
		httpReq.Header.Set("Accept", "text/event-stream")

		resp, err := client.Do(httpReq)
		if err != nil {
			attemptCancel(nil)
			if ctx.Err() != nil || attempt == maxAttempts {
				if attempt > 1 {
					return nil, nil, fmt.Errorf("post chat completions after %d attempts: %w", attempt, err)
				}
				return nil, nil, fmt.Errorf("post chat completions: %w", err)
			}
			if err := p.sleep(ctx, retryDelay(attempt, "")); err != nil {
				return nil, nil, err
			}
			continue
		}
		idle := p.idleTimeout
		if idle <= 0 {
			idle = streamIdleTimeout
		}
		resp.Body = newIdleBody(attemptCtx, resp.Body, idle, attemptCancel)
		if resp.StatusCode == http.StatusOK {
			return resp, attemptCtx, nil
		}
		b, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if readErr != nil && (ctx.Err() != nil || !retryableStatus(resp.StatusCode) || attempt == maxAttempts) {
			return nil, nil, fmt.Errorf("read chat completions error after %d attempts: %w", attempt, readErr)
		}
		if !retryableStatus(resp.StatusCode) || attempt == maxAttempts {
			if attempt > 1 {
				return nil, nil, fmt.Errorf("chat completions: status %d after %d attempts: %s", resp.StatusCode, attempt, string(b))
			}
			return nil, nil, fmt.Errorf("chat completions: status %d: %s", resp.StatusCode, string(b))
		}
		if err := p.sleep(ctx, retryDelay(attempt, resp.Header.Get("Retry-After"))); err != nil {
			return nil, nil, err
		}
	}
}

func retryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// retryDelay honors a seconds-form Retry-After (capped), otherwise equal-jitter exponential backoff.
func retryDelay(attempt int, retryAfter string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs >= 0 {
		return min(time.Duration(secs)*time.Second, maxRetryAfter)
	}
	half := (backoffBase << (attempt - 1)) / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

// sleep waits d or until ctx is done.
func (p *OpenAIProvider) sleep(ctx context.Context, d time.Duration) error {
	if p.wait != nil {
		return p.wait(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// streamSSE scans the SSE body line by line and pushes each parsed `data: {...}` onto ch.
// Exits and closes ch on ctx cancel / `[DONE]` / EOF.
//
// Tool call accumulation: the stream delivers tool_calls in fragments keyed by index;
// each index accumulates id/name/arguments, and on finish_reason="tool_calls" or [DONE]
// they are emitted as one complete ToolCall list, never incrementally, so nothing downstream parses half a JSON.
func streamSSE(ctx context.Context, body io.ReadCloser, ch chan<- Chunk) {
	defer body.Close()
	defer close(ch)
	scanSSE(ctx, body, ch)
}

func scanSSE(ctx context.Context, body io.ReadCloser, ch chan<- Chunk) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), 1<<20)

	// tool_calls accumulated by index; the index is a stable integer key in the protocol
	type partialCall struct {
		id        string
		name      string
		arguments strings.Builder
	}
	partials := map[int]*partialCall{}
	var sawToolCalls bool

	flushToolCalls := func() {
		if ctx.Err() != nil {
			return
		}
		if !sawToolCalls || len(partials) == 0 {
			return
		}
		idxs := make([]int, 0, len(partials))
		for k := range partials {
			idxs = append(idxs, k)
		}
		sort.Ints(idxs)
		calls := make([]ToolCall, 0, len(idxs))
		for _, i := range idxs {
			p := partials[i]
			calls = append(calls, ToolCall{
				ID:        p.id,
				Name:      p.name,
				Arguments: p.arguments.String(),
			})
		}
		select {
		case <-ctx.Done():
		case ch <- Chunk{ToolCalls: calls}:
		}
		partials = map[int]*partialCall{}
		sawToolCalls = false
	}

	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			flushToolCalls()
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
			case ch <- Chunk{Done: true}:
			}
			return
		}

		var delta openAIStreamChunk
		if err := json.Unmarshal([]byte(data), &delta); err != nil {
			continue // skip invalid JSON
		}
		for _, choice := range delta.Choices {
			// content delta
			if t := choice.Delta.Content; t != "" {
				select {
				case <-ctx.Done():
					return
				case ch <- Chunk{Text: t}:
				}
			}
			// tool_calls delta: accumulate by index
			for _, tc := range choice.Delta.ToolCalls {
				sawToolCalls = true
				p, ok := partials[tc.Index]
				if !ok {
					p = &partialCall{}
					partials[tc.Index] = p
				}
				if tc.ID != "" {
					p.id = tc.ID
				}
				if tc.Function.Name != "" {
					p.name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					p.arguments.WriteString(tc.Function.Arguments)
				}
			}
			// finish_reason="tool_calls" ends this round, so flush early (still wait for [DONE] to end the stream)
			if choice.FinishReason == "tool_calls" {
				flushToolCalls()
			}
		}
	}

	if err := scanner.Err(); err != nil {
		select {
		case <-ctx.Done():
		case ch <- Chunk{Err: err}:
		}
	}
}

// buildRequestBody builds the chat completions request body JSON.
// Uses Messages when non-empty; otherwise falls back to a single-turn System + User pair.
func buildRequestBody(req Request, defaultModel string) ([]byte, error) {
	model := req.Model
	if model == "" {
		model = defaultModel
	}

	var msgs []openAIMessage
	if len(req.Messages) > 0 {
		msgs = make([]openAIMessage, 0, len(req.Messages))
		for _, m := range req.Messages {
			om := openAIMessage{Role: m.Role, Content: m.Content, Name: m.Name, ToolCallID: m.ToolCallID}
			for _, tc := range m.ToolCalls {
				om.ToolCalls = append(om.ToolCalls, openAIToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: openAIFunctionCall{
						Name:      tc.Name,
						Arguments: tc.Arguments,
					},
				})
			}
			msgs = append(msgs, om)
		}
	} else {
		msgs = make([]openAIMessage, 0, 2)
		if req.System != "" {
			msgs = append(msgs, openAIMessage{Role: "system", Content: req.System})
		}
		if req.User != "" {
			msgs = append(msgs, openAIMessage{Role: "user", Content: req.User})
		}
	}

	body := openAIChatRequest{
		Model:       model,
		Messages:    msgs,
		Temperature: req.Temperature,
		Stream:      true,
	}
	// Tools take precedence over JSONSchema (function calling is already structured)
	if len(req.Tools) > 0 {
		body.Tools = make([]openAITool, 0, len(req.Tools))
		for _, t := range req.Tools {
			body.Tools = append(body.Tools, openAITool{
				Type: "function",
				Function: openAIFunctionDef{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.Parameters,
				},
			})
		}
	} else if req.JSONSchema != nil {
		body.ResponseFormat = &openAIResponseFormat{Type: "json_object"}
	}
	return json.Marshal(body)
}

// OpenAI chat completions request / response types
// kept together for easier maintenance

type openAIChatRequest struct {
	Model          string                `json:"model"`
	Messages       []openAIMessage       `json:"messages"`
	Temperature    float32               `json:"temperature,omitempty"`
	Stream         bool                  `json:"stream"`
	Tools          []openAITool          `json:"tools,omitempty"`
	ResponseFormat *openAIResponseFormat `json:"response_format,omitempty"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content,omitempty"`
	Name       string           `json:"name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAIResponseFormat struct {
	Type string `json:"type"`
}

type openAITool struct {
	Type     string            `json:"type"` // "function"
	Function openAIFunctionDef `json:"function"`
}

type openAIFunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type openAIToolCall struct {
	ID       string             `json:"id,omitempty"`
	Type     string             `json:"type,omitempty"` // "function"
	Function openAIFunctionCall `json:"function"`
}

type openAIFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"` // raw JSON string
}

// streaming SSE delta
type openAIStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content   string                `json:"content,omitempty"`
			ToolCalls []openAIDeltaToolCall `json:"tool_calls,omitempty"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason,omitempty"`
	} `json:"choices"`
}

type openAIDeltaToolCall struct {
	Index    int                `json:"index"`
	ID       string             `json:"id,omitempty"`
	Type     string             `json:"type,omitempty"`
	Function openAIFunctionCall `json:"function"`
}

// idleBody starts its clock at headers and refreshes it on bytes, including partial SSE lines.
type idleBody struct {
	io.ReadCloser
	mu        sync.Mutex
	timer     *time.Timer
	stop      func() bool
	cancel    context.CancelCauseFunc
	idle      time.Duration
	deadline  time.Time
	closed    bool
	expired   bool
	closeOnce sync.Once
	closeErr  error
}

func newIdleBody(ctx context.Context, body io.ReadCloser, idle time.Duration, cancel context.CancelCauseFunc) *idleBody {
	b := &idleBody{ReadCloser: body, idle: idle, cancel: cancel, deadline: time.Now().Add(idle)}
	b.mu.Lock()
	b.stop = context.AfterFunc(ctx, func() { b.closeBody() })
	b.timer = time.AfterFunc(idle, b.expire)
	b.mu.Unlock()
	return b
}

func (b *idleBody) expire() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	if left := time.Until(b.deadline); left > 0 {
		b.timer.Reset(left)
		b.mu.Unlock()
		return
	}
	b.expired = true
	b.mu.Unlock()
	b.cancel(fmt.Errorf("stream idle timeout: %w", context.DeadlineExceeded))
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	if b.expired {
		err = fmt.Errorf("stream idle timeout: %w", context.DeadlineExceeded)
	} else if n > 0 && !b.closed {
		b.deadline = time.Now().Add(b.idle)
		b.timer.Reset(b.idle)
	}
	b.mu.Unlock()
	return n, err
}

func (b *idleBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.timer.Stop()
	b.mu.Unlock()
	b.stop()
	b.cancel(nil)
	return b.closeBody()
}

func (b *idleBody) closeBody() error {
	b.closeOnce.Do(func() { b.closeErr = b.ReadCloser.Close() })
	return b.closeErr
}
