package oauth

import (
	"fmt"
	"net/url"
	"strings"
)

// apiBase is the GitHub REST API root.
const apiBase = "https://api.github.com"

// repoURL builds apiBase/repos/{owner}/{repo}/{rest...}, path-escaping each segment so caller input cannot reach another endpoint.
// Empty, "." and ".." segments are rejected because escaping leaves them as-is and servers may resolve them;
// "/" and "\" are rejected so a proxy that decodes %2F or %5C cannot split a segment.
func repoURL(owner, repo string, rest ...string) (string, error) {
	var b strings.Builder
	b.WriteString(apiBase + "/repos")
	for _, seg := range append([]string{owner, repo}, rest...) {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, `/\`) {
			return "", fmt.Errorf("oauth: invalid GitHub API path segment %q", seg)
		}
		b.WriteByte('/')
		b.WriteString(url.PathEscape(seg))
	}
	return b.String(), nil
}
