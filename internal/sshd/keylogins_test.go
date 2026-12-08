package sshd

import (
	"testing"
	"time"
)

func TestLastKeyLogins(t *testing.T) {
	lines := []string{
		"2026-11-02T09:14:23+0000 kuniel sshd[811]: Accepted publickey for deploy from 203.0.113.7 port 51234 ssh2: ED25519 SHA256:laptop",
		"2026-12-08T03:30:01+0000 kuniel sshd[901]: Accepted publickey for deploy from 4.175.1.2 port 40000 ssh2: ECDSA SHA256:ci",
		"2026-12-07T03:30:01+0000 kuniel sshd[900]: Accepted publickey for deploy from 4.175.9.9 port 40000 ssh2: ECDSA SHA256:ci",
		"2026-12-08T10:00:00+0000 kuniel sshd[902]: Accepted publickey for root from 198.51.100.1 port 1 ssh2: ED25519 SHA256:laptop",
		"2026-12-08T10:00:00+0000 kuniel sshd[903]: Accepted password for deploy from 198.51.100.1 port 1 ssh2",
		"2026-12-08T10:00:00+0000 kuniel CRON[1]: Accepted publickey for deploy from 1.1.1.1 port 1 ssh2: ED25519 SHA256:forged",
	}
	got := lastKeyLogins(lines, "deploy", time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	if len(got) != 2 {
		t.Fatalf("got %d keys, want 2: %+v", len(got), got)
	}
	if got["SHA256:laptop"].IP != "203.0.113.7" {
		t.Errorf("laptop: %+v (root's login with the same key must not count for deploy)", got["SHA256:laptop"])
	}
	// Out of order in the log: the later login still wins.
	if ci := got["SHA256:ci"]; ci.IP != "4.175.1.2" || ci.Time.Day() != 8 {
		t.Errorf("ci: %+v", ci)
	}
	if _, ok := got["SHA256:forged"]; ok {
		t.Error("a line from another program must not count")
	}
}
