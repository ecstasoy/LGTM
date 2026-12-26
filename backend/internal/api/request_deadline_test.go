package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ecstasoy/LGTM/backend/internal/agent"
	gh "github.com/ecstasoy/LGTM/backend/internal/github"
	"github.com/ecstasoy/LGTM/backend/internal/llm"
	"github.com/ecstasoy/LGTM/backend/internal/prctx"
	"github.com/ecstasoy/LGTM/backend/internal/store"
	"github.com/gin-gonic/gin"
)

func TestSSEWriteDeadlineAllWritersSurviveServerLifetime(t *testing.T) {
	for _, path := range []string{"initial", "cache", "review", "steer", "agent"} {
		t.Run(path, func(t *testing.T) {
			r := gin.New()
			r.GET("/", func(c *gin.Context) {
				_, finish := beginReview(c, Deps{sseWriteTimeout: 100 * time.Millisecond})
				defer finish()
				c.Header("Content-Type", "text/event-stream")
				for i := 0; i < 6; i++ {
					switch path {
					case "initial":
						writeSSE(c.Writer, "pr", gin.H{"id": i})
					case "cache":
						replayCached(c.Writer, cachedPayload{Summary: "cached"})
					case "review", "steer":
						writeSSERaw(c.Writer, "summary_delta", json.RawMessage(`{"delta":"text"}`))
					case "agent":
						a := &agent.Agent{}
						WireAgentSSE(a, c.Writer)
						a.OnText(c.Request.Context(), "delta")
					}
					c.Writer.Flush()
					time.Sleep(15 * time.Millisecond)
				}
			})
			s := httptest.NewUnstartedServer(r)
			s.Config.WriteTimeout = 30 * time.Millisecond
			s.Start()
			defer s.Close()
			resp, err := s.Client().Get(s.URL)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(body), "event:") < 6 {
				t.Fatalf("stream truncated: %s", body)
			}
		})
	}
}

func TestSSESlowReaderCancelsDownstream(t *testing.T) {
	for _, path := range []string{"initial", "cache", "review", "steer", "agent"} {
		t.Run(path, func(t *testing.T) {
			canceled := make(chan struct{})
			r := gin.New()
			r.GET("/", func(c *gin.Context) {
				ctx, finish := beginReview(c, Deps{sseWriteTimeout: 40 * time.Millisecond})
				defer finish()
				c.Header("Content-Type", "text/event-stream")
				text := strings.Repeat("x", 16<<20)
				switch path {
				case "initial":
					writeSSE(c.Writer, "files", text)
				case "cache":
					replayCached(c.Writer, cachedPayload{Summary: text})
				case "review", "steer":
					writeSSERaw(c.Writer, "summary_delta", json.RawMessage(`"`+text+`"`))
				case "agent":
					a := &agent.Agent{}
					WireAgentSSE(a, c.Writer)
					a.OnText(ctx, text)
				}
				c.Writer.Flush()
				<-ctx.Done()
				close(canceled)
			})
			s := httptest.NewServer(r)
			defer s.Close()
			conn, err := net.Dial("tcp", s.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.(*net.TCPConn).SetReadBuffer(1024)
			fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
			select {
			case <-canceled:
			case <-time.After(3 * time.Second):
				conn.Close()
				t.Fatal("slow reader did not cancel")
			}
		})
	}
}

func TestSSEFlushErrorCancels(t *testing.T) {
	canceled := make(chan struct{})
	r := gin.New()
	r.GET("/", func(c *gin.Context) {
		ctx, finish := beginReview(c, Deps{sseWriteTimeout: 40 * time.Millisecond})
		defer finish()
		c.Header("Content-Type", "text/event-stream")
		for ctx.Err() == nil {
			writeSSE(c.Writer, "delta", "x")
			c.Writer.Flush()
		}
		close(canceled)
	})
	s := httptest.NewServer(r)
	defer s.Close()
	conn, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
	bufio.NewReader(conn).ReadString('\n')
	conn.Close()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("disconnected writer did not cancel")
	}
}

type deadlineFetcher struct{}

func (deadlineFetcher) Fetch(ctx context.Context, _ string) (gh.PullRequest, error) {
	<-ctx.Done()
	return gh.PullRequest{}, ctx.Err()
}

type deadlineBuilder struct{}

func (deadlineBuilder) Build(ctx context.Context, _ gh.PullRequest) (prctx.Context, error) {
	<-ctx.Done()
	return prctx.Context{}, ctx.Err()
}
func (b deadlineBuilder) BuildWith(ctx context.Context, p gh.PullRequest, _ prctx.BuildOptions) (prctx.Context, error) {
	return b.Build(ctx, p)
}

type deadlineProvider struct{}

func (deadlineProvider) Stream(ctx context.Context, _ llm.Request) (<-chan llm.Chunk, error) {
	ch := make(chan llm.Chunk, 1)
	ch <- llm.Chunk{Text: "partial"}
	go func() { <-ctx.Done(); close(ch) }()
	return ch, nil
}

type deadlineStore struct {
	store.Store
	puts chan context.Context
}

func (s deadlineStore) Put(ctx context.Context, _ *store.Record) error {
	s.puts <- ctx
	<-ctx.Done()
	return ctx.Err()
}

func TestReviewDeadlineCoversFetchContextStagesAndPersistence(t *testing.T) {
	for _, phase := range []string{"fetch", "context", "stages", "persistence"} {
		t.Run(phase, func(t *testing.T) {
			s := newTestStore(t)
			d := Deps{reviewTimeout: 80 * time.Millisecond, Store: s, Fetcher: fakeFetcher{pr: gh.PullRequest{Owner: "o", Repo: "r", Number: 1, HeadSHA: "s", Files: []gh.File{{Path: "a.go", Patch: "+a"}}}}, Provider: dualMockProvider{textReply: "summary", jsonReply: `{"risks":[],"suggestions":[]}`}}
			puts := make(chan context.Context, 1)
			switch phase {
			case "fetch":
				d.Fetcher = deadlineFetcher{}
			case "context":
				d.Builder = deadlineBuilder{}
			case "stages":
				d.Provider = deadlineProvider{}
			case "persistence":
				d.Store = deadlineStore{Store: s, puts: puts}
			}
			srv := startTestServer(t, d)
			_, body := postJSON(t, srv, "/api/review", map[string]string{"url": "https://github.com/o/r/pull/1"})
			if !strings.Contains(body, "error") {
				t.Fatalf("missing timeout error: %s", body)
			}
			if strings.Contains(body, "event: review_id") {
				t.Fatal("persisted timed out review")
			}
			if phase == "persistence" {
				select {
				case ctx := <-puts:
					if ctx.Err() != context.DeadlineExceeded {
						t.Fatal(ctx.Err())
					}
				default:
					t.Fatal("persistence not reached")
				}
			}
			recs, err := s.List(context.Background(), nil, 10)
			if err != nil || len(recs) != 0 {
				t.Fatalf("partial persisted: %v %v", recs, err)
			}
		})
	}
}

func TestSteerDeadlineCoversContextStageAndAgent(t *testing.T) {
	for _, phase := range []string{"context", "stage", "agent"} {
		t.Run(phase, func(t *testing.T) {
			s := newTestStore(t)
			id := seedSteerReview(t, s)
			d := Deps{Store: s, Provider: deadlineProvider{}, reviewTimeout: 60 * time.Millisecond}
			if phase == "context" {
				d.Builder = deadlineBuilder{}
			}
			mode := "stage"
			if phase == "agent" {
				mode = "agent"
			}
			srv := startTestServer(t, d)
			_, body := postJSON(t, srv, "/api/review/"+id+"/steer", map[string]string{"text": "check", "mode": mode})
			if !strings.Contains(body, "error") {
				t.Fatalf("missing timeout error: %s", body)
			}
			if strings.Contains(body, "event: agent_reply") {
				t.Fatal("timed out agent reported success")
			}
		})
	}
}

func TestReviewRetainsEarlierCallerDeadline(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", nil).WithContext(parent)
	ctx, finish := beginReview(c, Deps{reviewTimeout: time.Second})
	defer finish()
	want, _ := parent.Deadline()
	got, _ := ctx.Deadline()
	if !got.Equal(want) {
		t.Fatal("caller deadline extended")
	}
	cancel()
	<-ctx.Done()
	if ctx.Err() != context.Canceled {
		t.Fatal("caller cancellation lost")
	}
}

func TestReviewFinishDoesNotDuplicateTerminalFrames(t *testing.T) {
	for _, mode := range []string{"success", "error", "stage"} {
		t.Run(mode, func(t *testing.T) {
			r := gin.New()
			r.GET("/", func(c *gin.Context) {
				ctx, finish := beginReview(c, Deps{reviewTimeout: 20 * time.Millisecond})
				defer finish()
				c.Header("Content-Type", "text/event-stream")
				if mode == "error" {
					writeSSE(c.Writer, "error", gin.H{"message": "context failed"})
				}
				if mode == "stage" {
					writeSSERaw(c.Writer, "done", json.RawMessage(`{"stage":"summary"}`))
				} else {
					writeSSE(c.Writer, "done", gin.H{})
				}
				c.Writer.Flush()
				<-ctx.Done()
			})
			s := httptest.NewServer(r)
			defer s.Close()
			resp, err := s.Client().Get(s.URL)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			var terminal, errors int
			for _, frame := range parseSSE(string(body)) {
				if frame.Type == "done" && frame.Data == "{}" {
					terminal++
				}
				if frame.Type == "error" {
					errors++
				}
			}
			wantErrors := 1
			if mode == "success" {
				wantErrors = 0
			}
			if terminal != 1 || errors != wantErrors {
				t.Fatalf("terminal=%d errors=%d: %s", terminal, errors, body)
			}
		})
	}
}
