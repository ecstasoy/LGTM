package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ecstasoy/LGTM/backend/internal/session"
	"github.com/ecstasoy/LGTM/backend/internal/store"
	"github.com/gin-gonic/gin"
)

func testNotifications(t *testing.T, caches ...store.Cache) {
	t.Helper()
	ctx := context.Background()
	login := fmt.Sprintf("notification-test-%d", time.Now().UnixNano())
	c := caches[0]
	t.Cleanup(func() { _ = c.Delete(ctx, notifKey(login)) })
	fetch := func(since string) []Notification {
		t.Helper()
		w := httptest.NewRecorder()
		gc, _ := gin.CreateTestContext(w)
		gc.Set(sessionCtxKey, &session.Session{Login: login})
		gc.Request = httptest.NewRequest(http.MethodGet, "/api/notifications?since="+since, nil)
		GetNotificationsHandler(c)(gc)
		if w.Code != http.StatusOK {
			t.Fatalf("HTTP %d", w.Code)
		}
		var list []Notification
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		return list
	}
	legacy := Notification{ID: "legacy", ReviewID: "review", Owner: "owner", Repo: "repo", PR: 42, Title: "title", Source: "webhook", CreatedAt: "2026-01-01T00:00:00Z"}
	raw, _ := json.Marshal([]Notification{legacy})
	if err := c.Set(ctx, notifKey(login), raw, time.Hour); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			PushNotification(ctx, caches[i%len(caches)], login, Notification{ID: fmt.Sprint(i), Source: "webhook"})
		}()
	}
	wg.Wait()
	list := fetch("")
	if len(list) != 41 {
		t.Fatalf("lost notifications: %d", len(list))
	}
	seen := map[string]bool{}
	for _, n := range list {
		if seen[n.ID] {
			t.Errorf("duplicate %s", n.ID)
		}
		seen[n.ID] = true
		if _, err := time.Parse(time.RFC3339, n.CreatedAt); err != nil {
			t.Errorf("timestamp: %v", err)
		}
	}
	if !reflect.DeepEqual(list[40], legacy) {
		t.Errorf("legacy fields changed: %+v", list[40])
	}
	if got := fetch(list[10].ID); !reflect.DeepEqual(got, list[:10]) {
		t.Error("since did not return newer entries")
	}
	if got := fetch(list[0].ID); len(got) != 0 {
		t.Error("latest since should be empty")
	}
	if got := fetch("unknown"); !reflect.DeepEqual(got, list) {
		t.Error("unknown since should return all")
	}
	for i := range 60 {
		PushNotification(ctx, c, login, Notification{ID: fmt.Sprintf("new-%d", i)})
	}
	list = fetch("")
	if len(list) != 50 {
		t.Fatalf("bound: %d", len(list))
	}
	for i, n := range list {
		if n.ID != fmt.Sprintf("new-%d", 59-i) {
			t.Errorf("newest-first order: %d=%s", i, n.ID)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	PushNotification(canceled, c, login, Notification{ID: "canceled"})
	if got := fetch(""); !reflect.DeepEqual(got, list) {
		t.Error("canceled push changed notifications")
	}
	if err := c.Set(ctx, notifKey(login), []byte("invalid JSON"), time.Hour); err != nil {
		t.Fatal(err)
	}
	PushNotification(ctx, c, login, Notification{ID: "failed"})
	got, _, err := c.Get(ctx, notifKey(login))
	if err != nil || string(got) != "invalid JSON" {
		t.Errorf("failed append overwrote data: %q %v", got, err)
	}
	if got := fetch(""); len(got) != 0 {
		t.Error("corrupt data should fail gracefully")
	}
}

func TestNotifications(t *testing.T) {
	c := store.NewMemoryCache(time.Minute)
	defer c.Close()
	testNotifications(t, c)
}

func TestRedisNotifications(t *testing.T) {
	url := os.Getenv("REDIS_TEST_URL")
	if url == "" {
		t.Skip("REDIS_TEST_URL not set")
	}
	var caches []store.Cache
	for range 2 {
		c, err := store.NewRedisCache(url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		caches = append(caches, c)
	}
	testNotifications(t, caches...)
}

type failedNotificationCache struct {
	store.Cache
	calls int
}

func (c *failedNotificationCache) PrependJSON(context.Context, string, []byte, int, time.Duration) error {
	c.calls++
	return errors.New("cache unavailable")
}

func TestPushNotificationFailureIsGraceful(t *testing.T) {
	c := &failedNotificationCache{}
	PushNotification(context.Background(), c, "user", Notification{})
	if c.calls != 1 {
		t.Fatal("missing atomic append")
	}
	PushNotification(context.Background(), c, "", Notification{})
	PushNotification(context.Background(), nil, "user", Notification{})
	if c.calls != 1 {
		t.Fatal("empty login should be ignored")
	}
}
