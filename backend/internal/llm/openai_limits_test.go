package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

type idleCloseSignalBody struct {
	io.Reader
	closed chan struct{}
	once   sync.Once
}

func (b *idleCloseSignalBody) Close() error { b.once.Do(func() { close(b.closed) }); return nil }

func TestIdleTimeoutWinsOverBufferedOutputAndDone(t *testing.T) {
	for _, doneFrame := range []bool{false, true} {
		t.Run(fmt.Sprint(doneFrame), func(t *testing.T) {
			data := strings.Repeat("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n", 40)
			if doneFrame {
				data += "data: [DONE]\n\n"
			}
			body := &idleCloseSignalBody{Reader: strings.NewReader(data), closed: make(chan struct{})}
			p := NewOpenAIProvider("http://upstream.invalid", "", "")
			p.idleTimeout = 40 * time.Millisecond
			p.streamTimeout = 3 * time.Second
			var attempts atomic.Int32
			p.HTTPClient = &http.Client{Transport: limitsTransport(func(r *http.Request) (*http.Response, error) {
				attempts.Add(1)
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body, Request: r}, nil
			})}
			ch, err := p.Stream(context.Background(), Request{})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-body.closed:
			case <-time.After(time.Second):
				t.Fatal("idle timeout did not fire")
			}
			// Keep the consumer paused after idle cancellation, then inspect the terminal result.
			time.Sleep(20 * time.Millisecond)
			timer := time.NewTimer(300 * time.Millisecond)
			defer timer.Stop()
			var got error
			count := 0
			for {
				select {
				case chunk, ok := <-ch:
					if !ok {
						if !errors.Is(got, context.DeadlineExceeded) {
							t.Errorf("idle timeout hidden: error=%v", got)
						}
						if count > cap(ch) {
							t.Errorf("sender kept running after idle cancellation: %d chunks", count)
						}
						if attempts.Load() != 1 {
							t.Error("stream retried after output")
						}
						return
					}
					count++
					if chunk.Done {
						t.Error("buffered DONE won over idle timeout")
					}
					if chunk.Err != nil {
						got = chunk.Err
					}
				case <-timer.C:
					t.Fatal("idle termination waited for total deadline")
				}
			}
		})
	}
}

func TestRetryableIdleAttemptDoesNotCancelSuccessfulStream(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	p := NewOpenAIProvider("http://upstream.invalid", "", "")
	p.idleTimeout = 30 * time.Millisecond
	p.wait = func(context.Context, time.Duration) error { return nil }
	var attempts atomic.Int32
	p.HTTPClient = &http.Client{Transport: limitsTransport(func(r *http.Request) (*http.Response, error) {
		if attempts.Add(1) == 1 {
			return &http.Response{StatusCode: 503, Header: make(http.Header), Body: reader, Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Request: r}, nil
	})}
	ch, err := p.Stream(context.Background(), Request{})
	if err != nil {
		t.Fatal(err)
	}
	done := false
	for c := range ch {
		if c.Err != nil {
			t.Fatal(c.Err)
		}
		done = done || c.Done
	}
	if !done || attempts.Load() != 2 {
		t.Fatalf("done=%v attempts=%d", done, attempts.Load())
	}
}
