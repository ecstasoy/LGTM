package github

import (
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// ErrInvalidPRURL means the string is not a valid GitHub PR URL.
var ErrInvalidPRURL = errors.New("invalid GitHub PR URL")

var (
	ownerPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_-]{0,38})$`)
	repoPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// ParseURL extracts owner, repo and number from a PR URL such as:
//
//	https://github.com/owner/repo/pull/123
//	https://github.com/owner/repo/pull/123/files
//	with or without a trailing slash
func ParseURL(raw string) (owner, repo string, number int, err error) {
	u, parseErr := url.Parse(strings.TrimSpace(raw))
	if parseErr != nil {
		return "", "", 0, ErrInvalidPRURL
	}
	if u.Host != "github.com" {
		return "", "", 0, ErrInvalidPRURL
	}
	// split the escaped path, then decode each name, so an encoded "/" stays in its segment and fails the name check
	parts := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	// expected: [owner, repo, "pull", number, ...]
	if len(parts) < 4 || parts[2] != "pull" {
		return "", "", 0, ErrInvalidPRURL
	}
	owner, ownerErr := url.PathUnescape(parts[0])
	repo, repoErr := url.PathUnescape(parts[1])
	if ownerErr != nil || repoErr != nil || !validOwner(owner) || !validRepo(repo) {
		return "", "", 0, ErrInvalidPRURL
	}
	n, convErr := strconv.Atoi(parts[3])
	if convErr != nil || n <= 0 {
		return "", "", 0, ErrInvalidPRURL
	}
	return owner, repo, n, nil
}

// validOwner matches GitHub user and organization names, including Enterprise Managed User logins like "octocat_acme".
func validOwner(s string) bool { return ownerPattern.MatchString(s) }

// validRepo matches GitHub repository names, excluding the dot segments "." and "..".
func validRepo(s string) bool { return s != "." && s != ".." && repoPattern.MatchString(s) }
