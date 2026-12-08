package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamIdleAfterHeadersAndPartialFrames(t *testing.T) {
	for _, partial := range []string{"", "data: {", "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"} {
		t.Run(partial, func(t *testing.T) {
			var calls atomic.Int32
			canceled := make(chan struct{})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, partial)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				close(canceled)
			}))
			defer s.Close()
			p := NewOpenAIProvider(s.URL, "", "")
			p.idleTimeout = 40 * time.Millisecond
			ch, err := p.Stream(context.Background(), Request{})
			if err != nil {
				t.Fatal(err)
			}
			var got error
			for c := range ch {
				if c.Err != nil {
					got = c.Err
				}
			}
			if !errors.Is(got, context.DeadlineExceeded) {
				t.Fatalf("want idle error, got %v", got)
			}
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("upstream not canceled")
			}
			if calls.Load() != 1 {
				t.Fatal("retried after streaming")
			}
		})
	}
}

func TestStreamBytesRefreshIdleAndTotalStillBounds(t *testing.T) {
	for _, total := range []bool{false, true} {
		t.Run(fmt.Sprint(total), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for i := 0; i < 12; i++ {
					fmt.Fprint(w, ":") // No newline: activity must be measured below Scanner.
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
						return
					case <-time.After(10 * time.Millisecond):
					}
				}
				fmt.Fprint(w, "\n\ndata: [DONE]\n\n")
			}))
			defer s.Close()
			p := NewOpenAIProvider(s.URL, "", "")
			p.idleTimeout = 80 * time.Millisecond
			if total {
				p.streamTimeout = 60 * time.Millisecond
			}
			ch, err := p.Stream(context.Background(), Request{})
			if err != nil {
				t.Fatal(err)
			}
			var got error
			var done bool
			for c := range ch {
				if c.Err != nil {
					got = c.Err
				}
				done = done || c.Done
			}
			if total {
				if !errors.Is(got, context.DeadlineExceeded) || done {
					t.Fatalf("total deadline: err=%v done=%v", got, done)
				}
			} else if got != nil || !done {
				t.Fatalf("healthy stream: err=%v done=%v", got, done)
			}
		})
	}
}

func TestStreamCallerDeadline(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	p := NewOpenAIProvider(s.URL, "", "")
	ch, err := p.Stream(ctx, Request{})
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("caller deadline lost")
	}
}

type limitsTransport func(*http.Request) (*http.Response, error)

func (f limitsTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStreamCustomBodyClosedOnDeadline(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	p := NewOpenAIProvider("http://upstream.invalid", "", "")
	p.idleTimeout = 30 * time.Millisecond
	p.HTTPClient = &http.Client{Transport: limitsTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: reader, Request: r}, nil
	})}
	ch, err := p.Stream(context.Background(), Request{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		var got error
		for chunk := range ch {
			if chunk.Err != nil {
				got = chunk.Err
			}
		}
		done <- got
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("custom body read leaked")
	}
}

func TestStreamTotalDeadlineWithUnreadOutput(t *testing.T) {
	p := NewOpenAIProvider("http://upstream.invalid", "", "")
	p.streamTimeout = 30 * time.Millisecond
	p.HTTPClient = &http.Client{Transport: limitsTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(strings.Repeat("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n", 100))), Request: r}, nil
	})}
	ch, err := p.Stream(context.Background(), Request{})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		var got error
		for chunk := range ch {
			if chunk.Err != nil {
				got = chunk.Err
			}
		}
		done <- got
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked output leaked")
	}
}
