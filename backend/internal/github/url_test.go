package github

import (
	"strings"
	"testing"
)

func TestParseURL(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		owner   string
		repo    string
		number  int
		wantErr bool
	}{
		{"基本形态", "https://github.com/ecstasoy/LGTM/pull/3", "ecstasoy", "LGTM", 3, false},
		{"带 /files 后缀", "https://github.com/golang/go/pull/12345/files", "golang", "go", 12345, false},
		{"末尾斜杠", "https://github.com/golang/go/pull/1/", "golang", "go", 1, false},
		{"前后空白", "  https://github.com/golang/go/pull/1  ", "golang", "go", 1, false},
		{"非 github 域名", "https://gitlab.com/owner/repo/pull/1", "", "", 0, true},
		{"非 pull 路径", "https://github.com/golang/go/issues/1", "", "", 0, true},
		{"编号缺失", "https://github.com/golang/go/pull/", "", "", 0, true},
		{"编号非数字", "https://github.com/golang/go/pull/abc", "", "", 0, true},
		{"编号为 0", "https://github.com/golang/go/pull/0", "", "", 0, true},
		{"编号为负", "https://github.com/golang/go/pull/-5", "", "", 0, true},
		{"空串", "", "", "", 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			owner, repo, number, err := ParseURL(c.input)
			if c.wantErr {
				if err == nil {
					t.Fatalf("期望错误，但 owner=%q repo=%q number=%d", owner, repo, number)
				}
				return
			}
			if err != nil {
				t.Fatalf("意外错误: %v", err)
			}
			if owner != c.owner || repo != c.repo || number != c.number {
				t.Errorf("got (%q, %q, %d), want (%q, %q, %d)",
					owner, repo, number, c.owner, c.repo, c.number)
			}
		})
	}
}

func TestParseURL_OwnerRepoValidation(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	cases := []struct {
		ownerRepo string
		ok        bool
	}{
		{"a-b/c.d", true},
		{"A9/x_y-z.v2", true},
		{"Hello%2DWorld/x", true},
		{"o/%2Egithub", true},
		{"%6fctocat/r", true},
		{"octocat_acme/repo", true},
		{"a_b/c", true},
		{long(39) + "/r", true},
		{"o/" + long(100), true},
		{"../x", false},
		{"a b/c", false},
		{"a%20b/c", false},
		{"-a/b", false},
		{"_a/b", false},
		{long(40) + "/r", false},
		{"a/..", false},
		{"a/.", false},
		{"a/%2E%2E", false},
		{"a/b%2Fc", false},
		{"o/r%2Fpull%2F1", false},
		{"o%2Fr/x", false},
		{"a/b c", false},
		{"o/" + long(101), false},
	}
	for _, c := range cases {
		t.Run(c.ownerRepo, func(t *testing.T) {
			owner, repo, _, err := ParseURL("https://github.com/" + c.ownerRepo + "/pull/1")
			if c.ok && err != nil {
				t.Fatalf("want ok, got %v", err)
			}
			if !c.ok && err == nil {
				t.Fatalf("want error, got owner=%q repo=%q", owner, repo)
			}
		})
	}
}

func TestParseURL_ReturnsDecodedOwnerRepo(t *testing.T) {
	owner, repo, _, err := ParseURL("https://github.com/Hello%2DWorld/%2Egithub/pull/1")
	if err != nil || owner != "Hello-World" || repo != ".github" {
		t.Fatalf("got (%q, %q, %v), want (\"Hello-World\", \".github\", nil)", owner, repo, err)
	}
}
