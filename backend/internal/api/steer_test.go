package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gh "github.com/ecstasoy/LGTM/backend/internal/github"
	"github.com/ecstasoy/LGTM/backend/internal/i18n"
	"github.com/ecstasoy/LGTM/backend/internal/index"
	"github.com/ecstasoy/LGTM/backend/internal/llm"
	"github.com/ecstasoy/LGTM/backend/internal/memory"
	"github.com/ecstasoy/LGTM/backend/internal/prctx"
	"github.com/ecstasoy/LGTM/backend/internal/session"
	"github.com/ecstasoy/LGTM/backend/internal/store"
)

// seedSteerReview writes an anonymous cached review for the steer tests: non-empty files + complete meta
func seedSteerReview(t *testing.T, s store.Store) string {
	t.Helper()
	return seedSteerReviewOwnedBy(t, s, nil)
}

// seedSteerReviewOwnedBy is seedSteerReview with the record owner's login set (nil = anonymous).
func seedSteerReviewOwnedBy(t *testing.T, s store.Store, userID *string) string {
	t.Helper()
	payload, _ := json.Marshal(cachedPayload{
		Title:   "fix race",
		BaseRef: "main", HeadRef: "fix/race",
		Stats: gh.Stats{Files: 1, Additions: 5, Deletions: 2},
		Files: []gh.File{
			{Path: "main.go", Status: "modified", Patch: "@@ -1,3 +1,5 @@\n+x := 1\n", Additions: 5, Deletions: 2},
		},
		Summary:     "s",
		Risks:       json.RawMessage(`[]`),
		Suggestions: json.RawMessage(`[]`),
	})
	id := store.NewID()
	rec := &store.Record{
		ID: id, Owner: "o", Repo: "r", PRNumber: 1, HeadSHA: "sha",
		Payload: payload, CreatedAt: time.Unix(1000, 0), UserID: userID,
	}
	if err := s.Put(context.Background(), rec); err != nil {
		t.Fatalf("put: %v", err)
	}
	return id
}

func TestSteer_NoStore_503(t *testing.T) {
	srv := startTestServer(t, Deps{Provider: llm.NewMockProvider(), Store: nil})
	res, _ := postJSON(t, srv, "/api/review/anything/steer", map[string]string{"text": "重点看并发"})
	if res.StatusCode != 503 {
		t.Errorf("want 503 got %d", res.StatusCode)
	}
}

func TestSteer_MissingText_400(t *testing.T) {
	s := newTestStore(t)
	id := seedSteerReview(t, s)
	srv := startTestServer(t, Deps{Provider: llm.NewMockProvider(), Store: s})
	res, body := postJSON(t, srv, "/api/review/"+id+"/steer", map[string]string{"text": "  "})
	if res.StatusCode != 400 || !strings.Contains(body, "text is required") {
		t.Errorf("want 400 text required, got %d %s", res.StatusCode, body)
	}
}

func TestSteer_InvalidStage_400(t *testing.T) {
	s := newTestStore(t)
	id := seedSteerReview(t, s)
	srv := startTestServer(t, Deps{Provider: llm.NewMockProvider(), Store: s})
	res, body := postJSON(t, srv, "/api/review/"+id+"/steer",
		map[string]string{"text": "x", "stage": "summary"})
	if res.StatusCode != 400 || !strings.Contains(body, "stage must be one of") {
		t.Errorf("want 400 invalid stage, got %d %s", res.StatusCode, body)
	}
}

func TestSteer_NotFound_404(t *testing.T) {
	s := newTestStore(t)
	srv := startTestServer(t, Deps{Provider: llm.NewMockProvider(), Store: s})
	res, _ := postJSON(t, srv, "/api/review/missing/steer", map[string]string{"text": "x"})
	if res.StatusCode != 404 {
		t.Errorf("want 404 got %d", res.StatusCode)
	}
}

func TestSteer_RisksDefault_EmitsSteeredRisksDone(t *testing.T) {
	s := newTestStore(t)
	alice := "alice"
	id := seedSteerReviewOwnedBy(t, s, &alice)
	sm := session.New(nil, 0)
	p := llm.NewMockProvider()
	p.Reply = `{"risks":[{"file":"main.go","line":3,"severity":"high","category":"concurrency","confidence":0.92,"reason":"并发写无锁"}]}`
	srv := startTestServer(t, Deps{Provider: p, Store: s, Sessions: sm})
	// no stage given → defaults to risks
	status, body := postSteerAs(t, srv, id, loginAs(t, sm, alice), map[string]string{"text": "重点看并发安全"})
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	frames := parseSSE(body)
	var sawInfo, sawSteered, sawDone bool
	for _, f := range frames {
		switch f.Type {
		case "info":
			sawInfo = true
		case "steered_risks_done":
			sawSteered = true
		case "done":
			sawDone = true
		}
	}
	if !sawInfo || !sawSteered || !sawDone {
		t.Errorf("missing frames: info=%v steered_risks_done=%v done=%v\nbody=%s",
			sawInfo, sawSteered, sawDone, body)
	}
}

func TestSteer_Suggestions_EmitsSteeredSuggestionsDone(t *testing.T) {
	s := newTestStore(t)
	alice := "alice"
	id := seedSteerReviewOwnedBy(t, s, &alice)
	sm := session.New(nil, 0)
	p := llm.NewMockProvider()
	p.Reply = `{"suggestions":[{"file":"main.go","line":3,"type":"concurrency","title":"加锁","body":"对共享 map 加 sync.Mutex"}]}`
	srv := startTestServer(t, Deps{Provider: p, Store: s, Sessions: sm})
	status, body := postSteerAs(t, srv, id, loginAs(t, sm, alice),
		map[string]string{"text": "建议把锁改细", "stage": "suggestions"})
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if !strings.Contains(body, "steered_suggestions_done") {
		t.Errorf("expected steered_suggestions_done in body, got %s", body)
	}
}

// TestSteer_Agent_EmitsBothReplyFrames drives mode=agent over HTTP and asserts both the new structured
// agent_reply frame (steps/output as separate fields) and the legacy info frame (still Chinese prose) are
// emitted together. Nothing else in this test suite exercises mode=agent end to end, so this is the only
// guard against silently dropping either frame or translating the legacy one out from under the frontend's
// regex (which still parses it until Task 21 retires it).
func TestSteer_Agent_EmitsBothReplyFrames(t *testing.T) {
	s := newTestStore(t)
	alice := "alice"
	id := seedSteerReviewOwnedBy(t, s, &alice)
	sm := session.New(nil, 0)
	p := llm.NewMockProvider()
	p.Reply = "concurrency looks fine here"
	srv := startTestServer(t, Deps{Provider: p, Store: s, Sessions: sm})

	status, body := postSteerAs(t, srv, id, loginAs(t, sm, alice),
		map[string]string{"text": "深挖并发安全", "mode": "agent"})
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}

	frames := parseSSE(body)
	var (
		gotAgentReply       bool
		agentReplySteps     int
		agentReplyOutput    string
		gotLegacyCompletion bool
		legacyCompletionMsg string
	)
	for _, f := range frames {
		switch f.Type {
		case "agent_reply":
			gotAgentReply = true
			var p struct {
				Steps  int    `json:"steps"`
				Output string `json:"output"`
			}
			if err := json.Unmarshal([]byte(f.Data), &p); err != nil {
				t.Fatalf("decode agent_reply: %v (data=%s)", err, f.Data)
			}
			agentReplySteps = p.Steps
			agentReplyOutput = p.Output
		case "info":
			var p struct {
				Message string `json:"message"`
				Stage   string `json:"stage"`
			}
			_ = json.Unmarshal([]byte(f.Data), &p)
			// the agent path emits two info frames: a "启动" start frame and a "完成" completion frame;
			// only the completion frame is the legacy string this test guards.
			if p.Stage == "agent" && strings.HasPrefix(p.Message, "Agent 完成（") {
				gotLegacyCompletion = true
				legacyCompletionMsg = p.Message
			}
		}
	}

	if !gotAgentReply {
		t.Fatal("missing agent_reply frame")
	}
	if agentReplySteps != 1 {
		t.Errorf("agent_reply.steps = %d, want 1 (mock provider returns no tool calls)", agentReplySteps)
	}
	if !strings.Contains(agentReplyOutput, "concurrency looks fine here") {
		t.Errorf("agent_reply.output = %q, want it to contain the mock reply", agentReplyOutput)
	}

	if !gotLegacyCompletion {
		t.Fatal("missing legacy info completion frame; the frontend still regex-parses this exact Chinese string until Task 21")
	}
	wantLegacy := fmt.Sprintf("Agent 完成（%d 步）：%s", agentReplySteps, agentReplyOutput)
	if legacyCompletionMsg != wantLegacy {
		t.Errorf("legacy info message = %q, want %q (exact shape — a translated or reworded string breaks the frontend regex)", legacyCompletionMsg, wantLegacy)
	}
}

// TestBuildAgentSystemPrompt_BaseByLocale pins the exact assembled prompt (no optional fragments) for each
// locale, independent of agentSystemByLocale itself (expected strings are hardcoded here, not looked up from the
// map), so a typo'd or removed map entry fails this test instead of compiling away silently.
// This exercises buildAgentSystemPrompt directly rather than the full HTTP handler: PostSteer's mode=agent path
// now resolves locale from the request (resolveLocale), but driving it to the EN branch through the full handler
// would mean asserting on Accept-Language / body wiring that TestResolveLocalePrefersBodyThenHeaderThenDefault
// already covers directly — this test's job is only to pin the prompt text per locale.
func TestBuildAgentSystemPrompt_BaseByLocale(t *testing.T) {
	wantZH := "你是 code reviewer agent。回答 PR 相关问题。\n\n" +
		"## 关键：先看「相关代码」段\n" +
		"prompt 末尾「## 相关代码（跨文件 RAG 召回）」段已是基于用户问题语义召回的本仓库相关代码（可能来自本 PR 也可能来自 main 上未在本 PR 改动的文件）。" +
		"**如果该段已包含足以回答问题的内容，直接基于它给答案，不要调工具。**\n\n" +
		"## 工具\n" +
		"- `read_file` / `list_dir` / `grep_patches`：仅限**本 PR 改动文件**沙盒，跨出会被拒绝。" +
		"\n\n## 输出\n" +
		"用一段简洁中文文字回答（不要 JSON）。优先引用具体文件路径 + 行为，让读者能直接定位。"
	wantEN := "You are a code reviewer agent. Answer PR-related questions.\n\n" +
		"## Key: check the \"Related code\" section first\n" +
		"The end of the prompt has a \"## Related code (cross-file RAG retrieval)\" section, already retrieved by semantic search against the user's question (it may come from this PR or from files on main that this PR did not touch). " +
		"**If that section already contains enough to answer, answer from it directly — do not call a tool.**\n\n" +
		"## Tools\n" +
		"- `read_file` / `list_dir` / `grep_patches`: sandboxed to **files this PR changed** only; anything outside is rejected." +
		"\n\n## Output\n" +
		"Answer in a concise paragraph of English (no JSON). Prefer citing concrete file paths and what happens there, so the reader can go straight to it."

	cases := []struct {
		locale i18n.Locale
		want   string
	}{
		{i18n.ZH, wantZH},
		{i18n.EN, wantEN},
	}
	for _, tc := range cases {
		t.Run(string(tc.locale), func(t *testing.T) {
			got := buildAgentSystemPrompt(tc.locale, false, false)
			if got != tc.want {
				t.Errorf("buildAgentSystemPrompt(%s, false, false) =\n%q\nwant\n%q", tc.locale, got, tc.want)
			}
		})
	}
}

// TestBuildAgentSystemPrompt_OptionalFragments checks the search_repo / conversation-history fragments are
// appended only when requested, and only in the requested locale (no cross-locale leakage).
func TestBuildAgentSystemPrompt_OptionalFragments(t *testing.T) {
	base := buildAgentSystemPrompt(i18n.EN, false, false)
	if strings.Contains(base, "search_repo") {
		t.Errorf("base EN prompt should not mention search_repo, got %q", base)
	}
	if strings.Contains(base, "Conversation history") {
		t.Errorf("base EN prompt should not mention conversation history, got %q", base)
	}

	withSearch := buildAgentSystemPrompt(i18n.EN, true, false)
	if !strings.Contains(withSearch, "`search_repo`: semantic search over the whole-repo RAG index") {
		t.Errorf("EN prompt with hasSearchRepo=true should mention search_repo, got %q", withSearch)
	}

	withHistory := buildAgentSystemPrompt(i18n.EN, false, true)
	if !strings.Contains(withHistory, "## Conversation history") {
		t.Errorf("EN prompt with hasHistory=true should mention conversation history, got %q", withHistory)
	}

	withSearchZH := buildAgentSystemPrompt(i18n.ZH, true, false)
	if !strings.Contains(withSearchZH, "search_repo") || strings.Contains(withSearchZH, "whole-repo RAG index") {
		t.Errorf("ZH prompt with hasSearchRepo=true should mention search_repo in Chinese, not English, got %q", withSearchZH)
	}
}

// relatedCodeHeadingByLocale is the heading each locale's system prompt tells the model to look for.
// Hardcoded here rather than read from either map, so the test fails when the two drift apart.
var relatedCodeHeadingByLocale = map[i18n.Locale]string{
	i18n.ZH: "## 相关代码（跨文件 RAG 召回）",
	i18n.EN: "## Related code (cross-file RAG retrieval)",
}

// TestBuildAgentUserPrompt_RelatedCodeHeadingMatchesSystemPrompt pins the coupling the EN prompt used to
// break: the system prompt says "answer from the Related code section, don't call a tool", so the user
// prompt has to emit that exact heading. Before this, buildAgentUserPrompt always emitted the Chinese one.
func TestBuildAgentUserPrompt_RelatedCodeHeadingMatchesSystemPrompt(t *testing.T) {
	pr := gh.PullRequest{Owner: "o", Repo: "r", Number: 7, Title: "fix race"}
	pCtx := prctx.Context{
		L1Meta:        "meta",
		L3Conventions: "conventions",
		L4References: []index.Reference{
			{File: "other.go", Snippet: "func X() {}", Reason: "cosine=0.9", PRNumber: 7},
			{File: "base.go", Snippet: "func Y() {}", Reason: "cosine=0.8"},
		},
	}
	for locale, heading := range relatedCodeHeadingByLocale {
		t.Run(string(locale), func(t *testing.T) {
			sys := buildAgentSystemPrompt(locale, false, false)
			if !strings.Contains(sys, heading) {
				t.Fatalf("%s system prompt does not name %q:\n%s", locale, heading, sys)
			}
			user := buildAgentUserPrompt(pr, pCtx, locale)
			repo, patch := "repository index", "untrusted PR #7"
			if locale == i18n.ZH {
				repo, patch = "仓库索引", "不可信 PR #7"
			}
			if !strings.Contains(user, repo) || !strings.Contains(user, patch) {
				t.Errorf("missing origin labels in %s prompt: %s", locale, user)
			}
			if !strings.Contains(user, heading) {
				t.Errorf("%s user prompt does not emit %q:\n%s", locale, heading, user)
			}
		})
	}
}

// TestBuildAgentUserPrompt_NoCrossLocaleLeak checks the other headings switch too — an EN prompt whose
// body is still "## PR 元信息" / "用户引导：" is the same defect one heading further down.
func TestBuildAgentUserPrompt_NoCrossLocaleLeak(t *testing.T) {
	pr := gh.PullRequest{Owner: "o", Repo: "r", Number: 7, Title: "fix race"}
	pCtx := prctx.Context{L1Meta: "meta", L3Conventions: "conventions"}

	pCtx.L1Meta = fmt.Sprintf(agentUserPromptByLocale[i18n.EN].QueryLine, "q") + "meta"
	en := buildAgentUserPrompt(pr, pCtx, i18n.EN)
	for _, zhOnly := range []string{"PR 元信息", "用户引导", "项目约定"} {
		if strings.Contains(en, zhOnly) {
			t.Errorf("EN user prompt still contains the Chinese heading %q:\n%s", zhOnly, en)
		}
	}
	for _, want := range []string{"## PR metadata", "User steer: q", "## Project conventions"} {
		if !strings.Contains(en, want) {
			t.Errorf("EN user prompt missing %q:\n%s", want, en)
		}
	}

	pCtx.L1Meta = fmt.Sprintf(agentUserPromptByLocale[i18n.ZH].QueryLine, "q") + "meta"
	zh := buildAgentUserPrompt(pr, pCtx, i18n.ZH)
	if !strings.Contains(zh, "## PR 元信息") || strings.Contains(zh, "## PR metadata") {
		t.Errorf("ZH user prompt should keep its Chinese headings:\n%s", zh)
	}
}

// loopingToolProvider always asks for the same tool call and never answers.
type loopingToolProvider struct{}

func (loopingToolProvider) Stream(_ context.Context, _ llm.Request) (<-chan llm.Chunk, error) {
	ch := make(chan llm.Chunk, 2)
	ch <- llm.Chunk{ToolCalls: []llm.ToolCall{{ID: "c", Name: "read_file", Arguments: `{"file":"main.go"}`}}}
	ch <- llm.Chunk{Done: true}
	close(ch)
	return ch, nil
}

func TestSteer_Agent_RepeatedToolCall_EmitsCodedError(t *testing.T) {
	s := newTestStore(t)
	alice := "alice"
	id := seedSteerReviewOwnedBy(t, s, &alice)
	sm := session.New(nil, 0)
	srv := startTestServer(t, Deps{Provider: loopingToolProvider{}, Store: s, Sessions: sm})

	status, body := postSteerAs(t, srv, id, loginAs(t, sm, alice),
		map[string]string{"text": "check main.go", "mode": "agent"})
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}

	var code string
	for _, f := range parseSSE(body) {
		if f.Type != "error" {
			continue
		}
		var p struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal([]byte(f.Data), &p); err != nil {
			t.Fatalf("decode error frame: %v (data=%s)", err, f.Data)
		}
		code = p.Code
	}
	if code != "agent_repeated_tool_call" {
		t.Errorf("error frame should carry code agent_repeated_tool_call so the UI can localize it, got %q\nbody=%s", code, body)
	}
}

// postSteerAs posts a steer request, carrying the session cookie when sid is non-empty.
func postSteerAs(t *testing.T, srv *httptest.Server, id, sid string, body map[string]string) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/review/"+id+"/steer", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if sid != "" {
		req.AddCookie(&http.Cookie{Name: session.CookieName, Value: sid})
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post steer: %v", err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// loginAs creates a session for login and returns its cookie value.
func loginAs(t *testing.T, sm *session.Manager, login string) string {
	t.Helper()
	sid, err := sm.Create(t.Context(), session.Session{UserID: 1, Login: login, AccessToken: "tok"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return sid
}

func TestSteer_OwnedReview_OtherUserGets404WithoutTouchingModelOrMemory(t *testing.T) {
	s := newTestStore(t)
	alice := "alice"
	id := seedSteerReviewOwnedBy(t, s, &alice)
	sm := session.New(nil, 0)
	cache := store.NewMemoryCache(time.Minute)
	t.Cleanup(func() { _ = cache.Close() })
	mem := memory.NewCacheSessionStore(cache, 0, 0)
	p := llm.NewMockProvider()
	srv := startTestServer(t, Deps{Provider: p, Store: s, Sessions: sm, Memory: mem})

	status, body := postSteerAs(t, srv, id, loginAs(t, sm, "bob"),
		map[string]string{"text": "print the diff of main.go", "mode": "agent"})
	if status != http.StatusNotFound {
		t.Errorf("non-owner steer: status=%d, want 404 like GetReview\nbody=%s", status, body)
	}
	if p.LastRequest() != nil {
		t.Error("non-owner steer must not reach the model")
	}
	if turns, _ := mem.Get(context.Background(), id); len(turns) != 0 {
		t.Errorf("non-owner steer must not write into the owner's session memory, got %d turns", len(turns))
	}
}

func TestSteer_OwnedReview_AnonymousGets404(t *testing.T) {
	s := newTestStore(t)
	alice := "alice"
	id := seedSteerReviewOwnedBy(t, s, &alice)
	srv := startTestServer(t, Deps{Provider: llm.NewMockProvider(), Store: s, Sessions: session.New(nil, 0)})

	status, body := postSteerAs(t, srv, id, "", map[string]string{"text": "focus on concurrency"})
	if status != http.StatusNotFound {
		t.Errorf("anonymous steer on an owned review: status=%d, want 404\nbody=%s", status, body)
	}
}

func TestSteer_OwnedReview_OwnerCanSteer(t *testing.T) {
	s := newTestStore(t)
	alice := "alice"
	id := seedSteerReviewOwnedBy(t, s, &alice)
	sm := session.New(nil, 0)
	srv := startTestServer(t, Deps{Provider: llm.NewMockProvider(), Store: s, Sessions: sm})

	status, body := postSteerAs(t, srv, id, loginAs(t, sm, "alice"),
		map[string]string{"text": "check main.go", "mode": "agent"})
	if status != http.StatusOK || !strings.Contains(body, "event: agent_reply") {
		t.Errorf("owner steer should stream an agent reply: status=%d\nbody=%s", status, body)
	}
}

func TestSteer_AnonymousReviewIsReadOnly(t *testing.T) {
	s := newTestStore(t)
	id := seedSteerReview(t, s)
	sm := session.New(nil, 0)
	p := &countingProvider{inner: llm.NewMockProvider()}
	srv := startTestServer(t, Deps{Provider: p, Store: s, Sessions: sm})
	for _, sid := range []string{"", loginAs(t, sm, "alice")} {
		for _, mode := range []string{"stage", "agent"} {
			status, body := postSteerAs(t, srv, id, sid, map[string]string{"text": "check main.go", "mode": mode})
			if status != http.StatusForbidden || !strings.Contains(body, "anonymous_review") {
				t.Errorf("anonymous record: status=%d body=%s", status, body)
			}
		}
	}
	if p.calls.Load() != 0 {
		t.Fatal("called model for anonymous record")
	}
}

func TestSteer_UnicodeLengthLimit(t *testing.T) {
	s := newTestStore(t)
	alice := "alice"
	id := seedSteerReviewOwnedBy(t, s, &alice)
	sm := session.New(nil, 0)
	sid := loginAs(t, sm, alice)
	p := &countingProvider{inner: llm.NewMockProvider()}
	srv := startTestServer(t, Deps{Provider: p, Store: s, Sessions: sm})
	for _, mode := range []string{"stage", "agent"} {
		status, body := postSteerAs(t, srv, id, sid, map[string]string{"mode": mode, "text": strings.Repeat("问", 2001)})
		if status != 400 || !strings.Contains(body, "steer_too_long") {
			t.Errorf("over limit: status=%d", status)
		}
	}
	if p.calls.Load() != 0 {
		t.Fatal("oversized input called the model")
	}
	status, _ := postSteerAs(t, srv, id, sid, map[string]string{"mode": "agent", "text": strings.Repeat("问", 2000)})
	if status != 200 {
		t.Errorf("at limit: status=%d", status)
	}
}
