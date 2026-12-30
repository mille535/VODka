package m3u

import (
	"net/url"
	"path"
	"strings"
)

// GetPhPCredentials reports whether raw is an Xtream-style playlist
// URL of the form /get.php?username=...&password=..., and if so
// returns the panel base URL (scheme and host, port kept) together
// with the credentials (spec section 4.2: suggest Xtream when
// possible). ok is false for anything else.
func GetPhPCredentials(raw string) (base, username, password string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", "", false
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return "", "", "", false
	}
	if u.Host == "" {
		return "", "", "", false
	}
	if !strings.EqualFold(path.Base(u.Path), "get.php") {
		return "", "", "", false
	}
	q := u.Query()
	username = q.Get("username")
	password = q.Get("password")
	if username == "" || password == "" {
		return "", "", "", false
	}
	return u.Scheme + "://" + u.Host, username, password, true
}
