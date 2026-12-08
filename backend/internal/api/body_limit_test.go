package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
