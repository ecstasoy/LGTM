package api

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ecstasoy/LGTM/backend/internal/llm"
	"github.com/ecstasoy/LGTM/backend/internal/session"
	"github.com/ecstasoy/LGTM/backend/internal/store"
)

func TestReviewBudget_FreeReplayAndEmptyPR(t *testing.T) {
	s := newTestStore(t)
	idx := &stubIndexer{}
	p := &countingProvider{inner: dualMockProvider{textReply: "ok", jsonReply: `{"risks":[],"suggestions":[]}`}}
	d := Deps{Fetcher: fakeFetcher{pr: samplePR()}, Store: s, Provider: p, Indexer: idx, DailyBudget: s.DailyBudget(5, 10)}
	srv := startTestServer(t, d)
	for i, locale := range []string{"en", "en", "zh"} {
		res, body := postJSON(t, srv, "/api/review", map[string]string{"url": "pr", "locale": locale})
		if i < 2 {
			if res.StatusCode != 200 || !strings.Contains(body, "event: done") {
				t.Fatalf("expected review or replay: %d %s", res.StatusCode, body)
			}
		} else if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" || !strings.Contains(body, CodeDailyBudget) || strings.Contains(body, "event:") {
			t.Fatalf("quota must reject before SSE: %d %s", res.StatusCode, body)
		}
	}
	if idx.calls != 1 || p.calls.Load() != 3 {
		t.Fatalf("indexing=%d calls=%d", idx.calls, p.calls.Load())
	}
	pr := samplePR()
	pr.Files = nil
	d.Fetcher = fakeFetcher{pr: pr}
	res, body := postJSON(t, startTestServer(t, d), "/api/review", map[string]string{"url": "pr"})
	if res.StatusCode != 200 || !strings.Contains(body, CodeEmptyPR) {
		t.Fatalf("empty PR charged: %d %s", res.StatusCode, body)
	}
	if err := d.DailyBudget.Reserve(t.Context(), "", 5); err != nil {
		t.Fatalf("unexpected global charge: %v", err)
	}
}

func TestDailyBudget_AccountAndGlobalSharedAcrossEndpoints(t *testing.T) {
	s := newTestStore(t)
	sm := session.New(nil, 0)
	alice := "alice"
	id := seedSteerReviewOwnedBy(t, s, &alice)
	d := Deps{Store: s, Sessions: sm, Fetcher: fakeFetcher{pr: samplePR()}, Provider: dualMockProvider{textReply: "ok", jsonReply: `{"risks":[],"suggestions":[]}`}, DailyBudget: s.DailyBudget(7, 12)}
	srv := startTestServer(t, d)
	sid := loginAs(t, sm, alice)
	if res, _ := postReviewAs(t, srv, sid); res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	if status, body := postSteerAs(t, srv, id, sid, map[string]string{"text": "review"}); status != 200 {
		t.Fatal(status, body)
	}
	// A different session and login for GitHub user ID 1 must still hit the account limit.
	if res, _ := postReviewAs(t, srv, loginAs(t, sm, "renamed")); res.StatusCode != 429 {
		t.Fatal(res.StatusCode)
	}
	bob, err := sm.Create(t.Context(), session.Session{UserID: 2, Login: "bob", AccessToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := postReviewAs(t, srv, bob); res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	if res, _ := postReviewAs(t, srv, ""); res.StatusCode != 429 {
		t.Fatal(res.StatusCode)
	}
}

func TestDailyBudget_AgentReservesAllStepsBeforeWork(t *testing.T) {
	s := newTestStore(t)
	sm := session.New(nil, 0)
	alice := "alice"
	id := seedSteerReviewOwnedBy(t, s, &alice)
	p := &countingProvider{inner: llm.NewMockProvider()}
	d := Deps{Store: s, Sessions: sm, Provider: p, DailyBudget: s.DailyBudget(7, 100)}
	status, body := postSteerAs(t, startTestServer(t, d), id, loginAs(t, sm, alice), map[string]string{"text": "review", "mode": "agent"})
	if status != 429 || !strings.Contains(body, CodeDailyBudget) || p.calls.Load() != 0 {
		t.Fatalf("%d %s", status, body)
	}
}

func TestDailyBudget_UnavailableFailsClosed(t *testing.T) {
	d := Deps{Fetcher: fakeFetcher{pr: samplePR()}, DailyBudget: &store.DailyBudget{}}
	res, body := postJSON(t, startTestServer(t, d), "/api/review", map[string]string{"url": "pr"})
	if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, CodeBudgetUnavailable) {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
}

func TestDailyBudget_SlashChargesOnceAndBlocksNextWebhook(t *testing.T) {
	api := &fakeGitHubAPI{}
	p := &countingProvider{inner: llm.NewMockProvider()}
	d, _ := slashDeps(t, api, p)
	d.DailyBudget = newTestStore(t).DailyBudget(1, 5)
	runSlashReview(d, slashArgs())
	first := p.calls.Load()
	if first == 0 {
		t.Fatal("slash review did not run")
	}
	if err := d.DailyBudget.Reserve(t.Context(), "", 1); !errors.Is(err, store.ErrDailyBudget) {
		t.Fatalf("slash missed global budget: %v", err)
	}
	pr := webhookPrivatePR()
	pr.HeadSHA = "cccccccccccccc"
	d.Fetcher = fakeFetcher{pr: pr}
	runWebhookReview(d, webhookArgs())
	if p.calls.Load() != first {
		t.Fatal("webhook exceeded daily budget")
	}
}

func TestDailyBudget_CustomModelsShareAccountLimit(t *testing.T) {
	s := newTestStore(t)
	sm := session.New(nil, 0)
	srv := startTestServer(t, Deps{
		Store: s, Sessions: sm, Fetcher: fakeFetcher{pr: samplePR()}, Models: testRegistry(),
		DailyBudget: s.DailyBudget(5, 100),
	})
	sid := loginAs(t, sm, "alice")
	res, body := postReviewBodyAs(t, srv, sid, map[string]string{"url": "pr", "model": "gpt"})
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "event: done") {
		t.Fatalf("signed-in model override: %d %s", res.StatusCode, body)
	}
	res, body = postReviewBodyAs(t, srv, sid, map[string]any{"url": "pr", "stage_models": map[string]string{"risks": "gpt"}})
	if res.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, CodeDailyBudget) {
		t.Fatalf("per-stage override must share the same budget: %d %s", res.StatusCode, body)
	}
}
