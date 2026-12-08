package api

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecstasoy/LGTM/backend/internal/api/middleware"
	"github.com/gin-gonic/gin"
)

func TestAllAPIRoutesRejectOversizeBeforeHandlers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, Deps{})
	for _, route := range r.Routes() {
		for _, unknown := range []bool{false, true} {
			t.Run(route.Method+route.Path+map[bool]string{false: "/length", true: "/chunked"}[unknown], func(t *testing.T) {
				limit := middleware.RequestBodyLimit
				if route.Path == "/api/webhook/github" {
					limit = middleware.WebhookBodyLimit
				}
				// A valid JSON prefix must not let a decoder bypass the trailing bytes.
				body := io.MultiReader(strings.NewReader("{}"), io.LimitReader(zeroSpaces{}, limit))
				req := httptest.NewRequest(route.Method, route.Path, body)
				if !unknown {
					req.ContentLength = limit + 2
				}
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != http.StatusRequestEntityTooLarge {
					t.Fatalf("status %d: %s", w.Code, w.Body.String())
				}
			})
		}
	}
}

type zeroSpaces struct{}

func (zeroSpaces) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

type countedBody struct{ n int64 }

func (b *countedBody) Read(p []byte) (int, error) { b.n += int64(len(p)); return zeroSpaces{}.Read(p) }
func (*countedBody) Close() error                 { return nil }

func TestDirectWebhookBoundsReadBeforeSignature(t *testing.T) {
	r := gin.New()
	r.POST("/", WebhookGitHub(Deps{}, "secret"))
	b := &countedBody{}
	req := httptest.NewRequest("POST", "/", nil)
	req.Body = b
	req.ContentLength = -1
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 413 || b.n != middleware.WebhookBodyLimit+1 {
		t.Fatalf("status=%d read=%d", w.Code, b.n)
	}
}

func TestBodyLimitPreservesSignatureAndJSONErrors(t *testing.T) {
	r := gin.New()
	RegisterWithSecret(r, Deps{}, "secret")
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/api/webhook/github", "{}", 401},
		{"/api/review", "{", 400},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", tc.path, bytes.NewBufferString(tc.body)))
		if w.Code != tc.status {
			t.Fatalf("%s: status %d", tc.path, w.Code)
		}
	}
}

func TestChunkedOversizeOnRealServer(t *testing.T) {
	r := gin.New()
	RegisterWithSecret(r, Deps{}, "secret")
	s := httptest.NewServer(r)
	defer s.Close()
	for _, path := range []string{"/api/review", "/api/webhook/github"} {
		limit := middleware.RequestBodyLimit
		if strings.Contains(path, "webhook") {
			limit = middleware.WebhookBodyLimit
		}
		req, _ := http.NewRequest("POST", s.URL+path, io.MultiReader(strings.NewReader("{}"), io.LimitReader(zeroSpaces{}, limit)))
		resp, err := s.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 413 {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}
	}
}

func TestUnterminatedOversizeUploadReturns413Promptly(t *testing.T) {
	for _, mount := range []string{"ordinary", "webhook", "direct-webhook"} {
		t.Run(mount, func(t *testing.T) {
			r := gin.New()
			var downstream atomic.Int32
			path := "/api/review"
			limit := middleware.RequestBodyLimit
			if mount != "ordinary" {
				path = "/api/webhook/github"
				limit = middleware.WebhookBodyLimit
			}
			if mount != "direct-webhook" {
				r.Use(middleware.BodyLimit(), func(c *gin.Context) { downstream.Add(1); c.Next() })
			}
			if mount == "ordinary" {
				r.POST(path, func(c *gin.Context) { c.Status(200) })
			} else {
				// An empty secret would produce 503 if the signature-verification branch were reached.
				r.POST(path, WebhookGitHub(Deps{}, ""))
			}
			s := httptest.NewUnstartedServer(r)
			s.Config.ReadTimeout = 3 * time.Second
			s.Config.WriteTimeout = 3 * time.Second
			s.Start()
			defer s.Close()
			conn, err := net.Dial("tcp", s.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n", path, limit+1)
			if _, err := io.CopyN(conn, zeroSpaces{}, limit+1); err != nil {
				t.Fatal(err)
			}
			fmt.Fprint(conn, "\r\n")
			// Leave the zero chunk unsent: rejecting the request must not drain to EOF.
			conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("413 delayed behind unfinished upload: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != 413 {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			if downstream.Load() != 0 {
				t.Fatal("oversized request reached downstream middleware")
			}
			if !resp.Close {
				t.Fatal("rejected unfinished upload must not be reused")
			}
		})
	}
}

func TestBodyLimitPreservesValidKeepAlive(t *testing.T) {
	r := gin.New()
	r.Use(middleware.BodyLimit())
	r.POST("/", func(c *gin.Context) { c.String(200, "ok") })
	s := httptest.NewServer(r)
	defer s.Close()
	conn, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(time.Second))
	reader := bufio.NewReader(conn)
	for i := 0; i < 2; i++ {
		fmt.Fprint(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 2\r\n\r\n{}")
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.Close {
			t.Fatalf("valid request lost keep-alive: %+v", resp)
		}
	}
}

func TestHTTP2UnterminatedOversizeUpload(t *testing.T) {
	r := gin.New()
	r.Use(middleware.BodyLimit())
	r.POST("/", func(c *gin.Context) { t.Error("oversized body reached handler") })
	s := httptest.NewUnstartedServer(r)
	s.EnableHTTP2 = true
	s.StartTLS()
	defer s.Close()
	reader, writer := io.Pipe()
	defer writer.Close()
	writeDone := make(chan struct{})
	go func() { defer close(writeDone); io.CopyN(writer, zeroSpaces{}, middleware.RequestBodyLimit+1) }()
	client := s.Client()
	client.Timeout = time.Second
	req, _ := http.NewRequest("POST", s.URL, reader)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.StatusCode != 413 {
		t.Fatalf("status %s, protocol %s", resp.Status, resp.Proto)
	}
	select {
	case <-writeDone:
	case <-time.After(time.Second):
		t.Fatal("upload writer leaked")
	}
}
