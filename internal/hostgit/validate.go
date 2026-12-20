package hostgit

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

func validateRepoURL(raw string, allowLocal bool) (string, error) {
	if raw == "" {
		return "", errors.New("must not be empty")
	}
	if strings.HasPrefix(raw, "-") {
		return "", errors.New("must not start with '-'")
	}
	if hasControlChars(raw) {
		return "", errors.New("must not contain control characters")
	}

	if allowLocal && !strings.Contains(raw, "://") {
		if strings.HasPrefix(strings.ToLower(raw), "ext::") {
			return "", errors.New("ext:: transport is not allowed")
		}
		// Reject SCP-style remote syntax (e.g. git@host:repo or host:repo),
		// while permitting Windows drive paths like C:\repo or C:/repo.
		if colonIdx := strings.IndexByte(raw, ':'); colonIdx >= 0 && !hasWindowsDrivePrefix(raw) {
			return "", errors.New("scp-style remote syntax is not allowed")
		}
		return "", nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("must be a valid URL")
	}
	if u.Opaque != "" {
		return "", errors.New("opaque URLs are not allowed")
	}
	if u.User != nil {
		return "", errors.New("embedded credentials are not allowed")
	}
	if u.RawQuery != "" {
		return "", errors.New("query strings are not allowed")
	}
	if u.Fragment != "" {
		return "", errors.New("fragments are not allowed")
	}

	scheme := strings.ToLower(u.Scheme)
	if allowLocal && scheme == "file" {
		return "", nil
	}
	if scheme != "https" || u.Hostname() == "" {
		return "", errors.New("must use https:// scheme with a non-empty host")
	}
	if strings.ContainsAny(u.Host, "*? \t") || strings.HasSuffix(u.Host, ":") {
		return "", errors.New("invalid host")
	}
	if port := u.Port(); port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", errors.New("invalid port")
		}
	}

	return fmt.Sprintf("%s://%s/", scheme, strings.ToLower(u.Host)), nil
}

func validateGitRef(ref string) error {
	if ref == "" {
		return errors.New("must not be empty")
	}
	if ref == "@" {
		return errors.New("invalid ref '@'")
	}
	if strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") {
		return errors.New("invalid ref prefix or suffix")
	}
	if hasControlChars(ref) {
		return errors.New("must not contain control characters")
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "//") || strings.Contains(ref, "@{") || strings.ContainsAny(ref, " \t~^:?*[\\") {
		return errors.New("contains forbidden git ref characters")
	}
	for _, seg := range strings.Split(ref, "/") {
		if strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return errors.New("invalid ref path segment")
		}
	}
	return nil
}

func validateAuthor(name, email string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("name must not be empty")
	}
	if strings.TrimSpace(email) == "" {
		return errors.New("email must not be empty")
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(email, "-") {
		return errors.New("must not start with '-'")
	}
	if hasControlChars(name) || hasControlChars(email) {
		return errors.New("must not contain control characters")
	}
	if strings.ContainsAny(name, "<>") || strings.ContainsAny(email, "<> \t") {
		return errors.New("contains invalid characters")
	}
	return nil
}

func validateCommitMessage(msg string) error {
	if strings.TrimSpace(msg) == "" {
		return errors.New("must not be empty")
	}
	if strings.ContainsRune(msg, '\x00') {
		return errors.New("must not contain NUL bytes")
	}
	return nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func hasWindowsDrivePrefix(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}
