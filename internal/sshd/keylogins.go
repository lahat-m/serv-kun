package sshd

import (
	"strings"
	"time"

	"github.com/lahat-m/serv-kun/internal/sshkeys"
)

// KeyLogin is the most recent login with one key.
type KeyLogin struct {
	Time time.Time // zero when the log line's timestamp couldn't be read
	IP   string
}

// LastKeyLogins reads sshd's log over the last window and returns, for each
// key fingerprint that logged in as username, its most recent login. source
// names the log it read.
func LastKeyLogins(username string, window time.Duration) (logins map[string]KeyLogin, source string, err error) {
	lines, source, err := Collect(window, "")
	if err != nil {
		return nil, "", err
	}
	return lastKeyLogins(lines, username, time.Now()), source, nil
}

func lastKeyLogins(lines []string, username string, now time.Time) map[string]KeyLogin {
	out := map[string]KeyLogin{}
	for _, line := range lines {
		prefix, msg, ok := splitMessage(line)
		if !ok || !strings.Contains(prefix, "sshd") {
			continue
		}
		l, ok := sshkeys.ParseLogin(msg)
		if !ok || l.User != username {
			continue
		}
		t := parseTimestamp(line, now)
		if prev, seen := out[l.Fingerprint]; seen && !t.IsZero() && t.Before(prev.Time) {
			continue
		}
		out[l.Fingerprint] = KeyLogin{Time: t, IP: l.IP}
	}
	return out
}
