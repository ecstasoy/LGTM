package oauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// pathRecorder starts a fake GitHub that records each request's escaped path and answers 418.
func pathRecorder(t *testing.T) (*Client, chan string) {
	t.Helper()
	paths := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.EscapedPath()
		http.Error(w, "stop", http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	return &Client{HTTPClient: &http.Client{Transport: rewriteHost{base: srv.URL}}}, paths
}

func TestAPICallsEscapePathSegments(t *testing.T) {
	c, paths := pathRecorder(t)
	ctx := context.Background()
	const o, r = "a b", "c?d#e"
	const prefix = "/repos/a%20b/c%3Fd%23e"
	cases := []struct {
		name string
		call func() error
		want string
	}{
		{"GetPullHeadSHA", func() error { _, err := c.GetPullHeadSHA(ctx, "t", o, r, 7); return err }, prefix + "/pulls/7"},
		{"GetRepoInstallationID", func() error { _, err := c.GetRepoInstallationID(ctx, "t", o, r); return err }, prefix + "/installation"},
		{"GetRepoPermission", func() error { _, err := c.GetRepoPermission(ctx, "t", o, r, "u#1"); return err }, prefix + "/collaborators/u%231/permission"},
		{"PostPRComment", func() error { _, err := c.PostPRComment(ctx, "t", o, r, 7, "b", "sha", "f.go", 0, 1); return err }, prefix + "/pulls/7/comments"},
		{"PostIssueComment", func() error { _, err := c.PostIssueComment(ctx, "t", o, r, 7, "b"); return err }, prefix + "/issues/7/comments"},
		{"DeletePRComment", func() error { return c.DeletePRComment(ctx, "t", o, r, 9) }, prefix + "/pulls/comments/9"},
		{"PostPRReview", func() error { _, err := c.PostPRReview(ctx, "t", o, r, 7, "sha", "b", nil); return err }, prefix + "/pulls/7/reviews"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = tc.call()
			select {
			case got := <-paths:
				if got != tc.want {
					t.Errorf("path = %q, want %q", got, tc.want)
				}
			default:
				t.Fatal("no request reached the server")
			}
		})
	}
}

func TestAPICallsRejectDotSegments(t *testing.T) {
	c, paths := pathRecorder(t)
	ctx := context.Background()
	for _, or := range [][2]string{{"..", "x"}, {"o", "."}, {"o", ".."}, {"", "r"}} {
		if _, err := c.GetPullHeadSHA(ctx, "t", or[0], or[1], 7); err == nil {
			t.Errorf("owner=%q repo=%q: want error", or[0], or[1])
		}
		select {
		case got := <-paths:
			t.Errorf("owner=%q repo=%q: request sent to %q", or[0], or[1], got)
		default:
		}
	}
	if _, err := c.GetRepoPermission(ctx, "t", "o", "r", ".."); err == nil {
		t.Error("username \"..\": want error")
	}
	select {
	case got := <-paths:
		t.Errorf("username \"..\": request sent to %q", got)
	default:
	}
}

func TestRepoURL(t *testing.T) {
	cases := []struct {
		owner, repo string
		rest        []string
		want        string
	}{
		{"a-b", "c.d", []string{"pulls", "7"}, "https://api.github.com/repos/a-b/c.d/pulls/7"},
		{"a b", "c%d", []string{"installation"}, "https://api.github.com/repos/a%20b/c%25d/installation"},
		{"o", "r", []string{"collaborators", "u#1", "permission"}, "https://api.github.com/repos/o/r/collaborators/u%231/permission"},
	}
	for _, c := range cases {
		got, err := repoURL(c.owner, c.repo, c.rest...)
		if err != nil || got != c.want {
			t.Errorf("repoURL(%q, %q, %q) = %q, %v; want %q", c.owner, c.repo, c.rest, got, err, c.want)
		}
	}
	for _, bad := range [][]string{{"..", "r"}, {"o", "."}, {"", "r"}, {"o", "r", ".."}, {"o", "r", ""}, {"a/b", "r"}, {"o", "a\\b"}, {"o", "r", "x/../y"}} {
		if got, err := repoURL(bad[0], bad[1], bad[2:]...); err == nil {
			t.Errorf("repoURL(%q) = %q, want error", bad, got)
		}
	}
}
