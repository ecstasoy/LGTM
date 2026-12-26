package index

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestEmbeddingDeadlineWithCustomClient(t *testing.T) {
	for _, headers := range []bool{false, true} {
		for _, caller := range []bool{false, true} {
			t.Run(map[bool]string{false: "headers", true: "body"}[headers]+map[bool]string{false: "/batch", true: "/caller"}[caller], func(t *testing.T) {
				canceled := make(chan struct{})
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					io.Copy(io.Discard, r.Body)
					if headers {
						io.WriteString(w, "{\"data\":[")
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
					close(canceled)
				}))
				defer s.Close()
				e := NewOpenAIEmbedder(s.URL, "", "")
				e.HTTPClient = s.Client()
				e.batchTimeout = 60 * time.Millisecond
				ctx := context.Background()
				if caller {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 30*time.Millisecond)
					defer cancel()
				}
				if _, err := e.Embed(ctx, []string{"test"}); err == nil {
					t.Fatal("expected timeout")
				}
				select {
				case <-canceled:
				case <-time.After(time.Second):
					t.Fatal("upstream not canceled")
				}
			})
		}
	}
}

func TestEmbeddingDefaultTransportIsPrivate(t *testing.T) {
	tr := defaultEmbeddingClient.Transport.(*http.Transport)
	if tr == http.DefaultTransport || tr.ResponseHeaderTimeout != 15*time.Second || tr.TLSHandshakeTimeout != 10*time.Second || tr.DialContext == nil {
		t.Fatal("incorrect transport defaults")
	}
}

type limitsTransport func(*http.Request) (*http.Response, error)

func (f limitsTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEmbeddingCustomBodyClosedOnDeadline(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	e := NewOpenAIEmbedder("http://upstream.invalid", "", "")
	e.batchTimeout = 30 * time.Millisecond
	e.HTTPClient = &http.Client{Transport: limitsTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: reader, Request: r}, nil
	})}
	done := make(chan error, 1)
	go func() { _, err := e.Embed(context.Background(), []string{"x"}); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected timeout")
		}
	case <-time.After(time.Second):
		t.Fatal("custom body read leaked")
	}
}
