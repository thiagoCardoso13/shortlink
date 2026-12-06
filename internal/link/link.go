// Package link holds the domain rules: what a short code is, what URLs we accept and which aliases are reserved.
package link

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

var (
	ErrNotFound   = errors.New("link not found")
	ErrExpired    = errors.New("link expired")
	ErrCodeTaken  = errors.New("code already taken")
	ErrForbidden  = errors.New("wrong delete token")
	ErrInvalidURL = errors.New("invalid url")
	ErrBadAlias   = errors.New("invalid alias")
)

// Link is a stored short link.
type Link struct {
	Code      string
	URL       string
	CreatedAt time.Time
	ExpiresAt *time.Time
	Clicks    int64
}

// Target is what the redirect path needs, and nothing more.
type Target struct {
	URL       string
	ExpiresAt *time.Time
}

// Expired reports whether the link no longer redirects at the given instant.
func (t Target) Expired(now time.Time) bool {
	return t.ExpiresAt != nil && !now.Before(*t.ExpiresAt)
}

const (
	alphabet   = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	CodeLength = 7
	MaxURLLen  = 2048
	minAlias   = 3
	maxAlias   = 32
)

// reserved words can never be codes: they are routes of the service itself.
var reserved = map[string]bool{
	"api": true, "healthz": true, "static": true, "admin": true, "favicon.ico": true, "robots.txt": true,
}

// NewCode returns n random base62 characters. It uses rejection sampling so every character is equally likely
// (256 is not a multiple of 62, so a plain modulo would favour the first characters).
func NewCode(n int) (string, error) {
	const limit = 256 - 256%len(alphabet) // 248
	out := make([]byte, 0, n)
	buf := make([]byte, n*2)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("random: %w", err)
		}
		for _, b := range buf {
			if int(b) >= limit {
				continue
			}
			out = append(out, alphabet[int(b)%len(alphabet)])
			if len(out) == n {
				break
			}
		}
	}
	return string(out), nil
}

// ValidateAlias checks a user-chosen code.
func ValidateAlias(alias string) error {
	if len(alias) < minAlias || len(alias) > maxAlias {
		return fmt.Errorf("%w: use %d to %d characters", ErrBadAlias, minAlias, maxAlias)
	}
	for _, c := range alias {
		ok := c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-' || c == '_'
		if !ok {
			return fmt.Errorf("%w: only letters, digits, - and _", ErrBadAlias)
		}
	}
	if reserved[strings.ToLower(alias)] {
		return fmt.Errorf("%w: reserved word", ErrBadAlias)
	}
	return nil
}

// ValidateURL accepts only absolute http(s) URLs and returns the normalised form. selfHosts are host names of
// this service: a link to ourselves is refused because it can only be a redirect loop.
func ValidateURL(raw string, selfHosts ...string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%w: empty", ErrInvalidURL)
	}
	if len(raw) > MaxURLLen {
		return "", fmt.Errorf("%w: longer than %d characters", ErrInvalidURL, MaxURLLen)
	}
	for _, c := range raw {
		if c < 0x20 || c == 0x7f {
			return "", fmt.Errorf("%w: control characters", ErrInvalidURL)
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: only http and https", ErrInvalidURL)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("%w: missing host", ErrInvalidURL)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: credentials in the url", ErrInvalidURL)
	}
	for _, s := range selfHosts {
		if s != "" && host == strings.ToLower(s) {
			return "", fmt.Errorf("%w: points to this service", ErrInvalidURL)
		}
	}
	u.Scheme = scheme
	return u.String(), nil
}
