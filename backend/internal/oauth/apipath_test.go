package oauth

import "testing"

func TestRepoURL(t *testing.T) {
	cases := []struct {
		owner, repo string
		rest        []string
		want        string
	}{
		{"a-b", "c.d", []string{"pulls", "7"}, "https://api.github.com/repos/a-b/c.d/pulls/7"},
		{"a b", "c%d", []string{"installation"}, "https://api.github.com/repos/a%20b/c%25d/installation"},
		{"o", "r", []string{"collaborators", "x/../y", "permission"}, "https://api.github.com/repos/o/r/collaborators/x%2F..%2Fy/permission"},
	}
	for _, c := range cases {
		got, err := repoURL(c.owner, c.repo, c.rest...)
		if err != nil || got != c.want {
			t.Errorf("repoURL(%q, %q, %q) = %q, %v; want %q", c.owner, c.repo, c.rest, got, err, c.want)
		}
	}
	for _, bad := range [][]string{{"..", "r"}, {"o", "."}, {"", "r"}, {"o", "r", ".."}, {"o", "r", ""}} {
		if got, err := repoURL(bad[0], bad[1], bad[2:]...); err == nil {
			t.Errorf("repoURL(%q) = %q, want error", bad, got)
		}
	}
}
