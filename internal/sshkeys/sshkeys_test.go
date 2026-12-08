package sshkeys

import (
	"reflect"
	"strings"
	"testing"
)

// Generated with ssh-keygen; the fingerprints are what `ssh-keygen -lf`
// printed for them, and what sshd logs on a login with each.
const (
	laptop   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGGMcMLGuYuoz2dROcSYa9YJ3zAtQrw02O7AWSapxTve old-laptop"
	laptopFP = "SHA256:velMkpn3a3xVYclF9WL8Axx1UhYwYjFeoGSDurwamgE"
	ci       = "ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBPT1CGYl8nmX0Ks68gj1EDaHu7CISydUMA8jEUnqoxqY4wR1JGBYUjcoPmVQVPbd1fAE88E+lMYW5ciwWuCDJAU= github-actions deploy"
	ciFP     = "SHA256:rlC7pJcySBuUgXRx6Arko0H4zJODmtw5LI8f+I4hzl0"
	rsa      = "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQCtAOXR1PInQaaI8D0zbz+3K+k75cS70uy0Wm2YRSQxFugFO8i+qBWC6yIfhY9zVmYX49QynZ0kGLPXHDyAiS3p9zIOZXuBFWNy03H9FOcqluy7ASxyxyQgHQ/oTBeavmwIvfGNz0cvGohdINK1FhuMWijj6iaLFVHCQ8cmQwIzXJPsVClkVR3NDkbLPZoWkUdmxZPizzwh7Tla8E5SPh8uYVRCv3DDrQhpf6Q2l6A0QtnfM9ODxCB2ypAinSuFo79gGGv1Zyu6pNrii/SB/AWuk2Jrkn34fdqVGn0JxaC1T9DMBWLKqwUx1ORAQnm7QoHqQFB1ELqyIT3cxw7dLj5d rsa-box"
	rsaFP    = "SHA256:rLzNqE+KzQLaF0o7G2orF/yK3R+434YbDTHTwPqisBM"
)

func TestParseMatchesSSHKeygenFingerprints(t *testing.T) {
	for line, fp := range map[string]string{laptop: laptopFP, ci: ciFP, rsa: rsaFP} {
		k, err := Parse(line)
		if err != nil {
			t.Fatalf("Parse(%q): %v", line, err)
		}
		if k.Fingerprint != fp {
			t.Errorf("fingerprint = %s, want %s", k.Fingerprint, fp)
		}
	}
	k, _ := Parse(ci)
	if k.Type != "ecdsa-sha2-nistp256" || k.Comment != "github-actions deploy" || k.Options != "" {
		t.Errorf("Parse = %+v", k)
	}
}

func TestParseWithOptions(t *testing.T) {
	k, err := Parse(`command="echo hi there",no-port-forwarding ` + laptop)
	if err != nil {
		t.Fatal(err)
	}
	if k.Options != `command="echo hi there",no-port-forwarding` || k.Fingerprint != laptopFP || k.Comment != "old-laptop" {
		t.Errorf("Parse = %+v", k)
	}
}

func TestParseRejectsDamage(t *testing.T) {
	ed25519Blob := strings.Fields(laptop)[1]
	for _, bad := range []string{
		"",
		"# comment",
		"hello world",
		"ssh-ed25519",
		"ssh-ed25519 not*base64 x",
		// Truncated in the middle, as a terminal wrap or a paste can do.
		"ssh-ed25519 " + ed25519Blob[:20] + " x",
		// Type says RSA, data says ed25519.
		"ssh-rsa " + ed25519Blob + " x",
		// A private key pasted by mistake.
		"-----BEGIN OPENSSH PRIVATE KEY-----",
	} {
		if k, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) = %+v, want an error", bad, k)
		}
	}
}

func TestParseAll(t *testing.T) {
	keys, bad := ParseAll(laptop + "\n\n# deploy\n" + ci + "\ngarbage line here\n")
	if len(keys) != 2 || len(bad) != 1 || !strings.HasPrefix(bad[0], "garbage") {
		t.Errorf("ParseAll = %d keys, bad %q", len(keys), bad)
	}
}

func TestMergeSkipsKnownFingerprints(t *testing.T) {
	existing := "# deploy key\n" + ci // no trailing newline
	again, _ := Parse(strings.Replace(laptop, "old-laptop", "same key, new comment", 1))
	first, _ := Parse(laptop)
	ciAgain, _ := Parse(ci)

	out, added := Merge(existing, []Key{first, again, ciAgain})
	if len(added) != 1 || added[0].Fingerprint != laptopFP {
		t.Fatalf("added = %+v", added)
	}
	want := "# deploy key\n" + ci + "\n" + laptop + "\n"
	if out != want {
		t.Errorf("Merge =\n%q\nwant\n%q", out, want)
	}
	if out2, added2 := Merge(out, []Key{first}); out2 != out || added2 != nil {
		t.Error("merging a key already there must change nothing")
	}
	if out3, _ := Merge("", []Key{first}); out3 != laptop+"\n" {
		t.Errorf("Merge into empty = %q", out3)
	}
}

func TestRemoveKeepsEverythingElse(t *testing.T) {
	existing := "# keys\n" + laptop + "\nsomething unparseable\n" + ci + "\n"
	out, removed := Remove(existing, []string{laptopFP, "SHA256:notthere"})
	if len(removed) != 1 || removed[0].Comment != "old-laptop" {
		t.Errorf("removed = %+v", removed)
	}
	if want := "# keys\nsomething unparseable\n" + ci + "\n"; out != want {
		t.Errorf("Remove =\n%q\nwant\n%q", out, want)
	}
}

func TestGitHubKeysURL(t *testing.T) {
	if u, err := GitHubKeysURL("lahat-m"); err != nil || u != "https://github.com/lahat-m.keys" {
		t.Errorf("GitHubKeysURL = %q, %v", u, err)
	}
	for _, bad := range []string{"", "-lead", "trail-", "a--b", "x/../y", "has space", "a.b", strings.Repeat("a", 40)} {
		if _, err := GitHubKeysURL(bad); err == nil {
			t.Errorf("GitHubKeysURL(%q) accepted", bad)
		}
	}
}

func TestParseLogin(t *testing.T) {
	l, ok := ParseLogin("Accepted publickey for deploy from 203.0.113.7 port 51234 ssh2: ED25519 " + laptopFP)
	if !ok || l != (Login{User: "deploy", IP: "203.0.113.7", Fingerprint: laptopFP}) {
		t.Errorf("ParseLogin = %+v, %v", l, ok)
	}
	// RSA logins carry the algorithm too; certificates add more after the fingerprint.
	l, ok = ParseLogin("Accepted publickey for root from 2001:db8::1 port 22 ssh2: RSA-SHA2-512 SHA256:abc+/def ID x (serial 1) CA ...")
	if !ok || l.Fingerprint != "SHA256:abc+/def" || l.IP != "2001:db8::1" {
		t.Errorf("ParseLogin RSA = %+v, %v", l, ok)
	}
	if _, ok := ParseLogin("Accepted password for deploy from 203.0.113.7 port 5 ssh2"); ok {
		t.Error("a password login has no key")
	}
}

func TestSSHSources(t *testing.T) {
	open := `Status: active
Logging: on (low)
Default: deny (incoming), allow (outgoing), deny (routed)

To                         Action      From
--                         ------      ----
22/tcp                     LIMIT IN    Anywhere
80/tcp                     ALLOW IN    Anywhere
22/tcp (v6)                LIMIT IN    Anywhere (v6)
`
	if got, ok := SSHSources(open, "22"); !ok || !reflect.DeepEqual(got, []string{"Anywhere"}) {
		t.Errorf("open: %v %v", got, ok)
	}
	restricted := `To                         Action      From
--                         ------      ----
22/tcp                     ALLOW IN    198.51.100.4
22/tcp                     ALLOW IN    203.0.113.0/24
443/tcp                    ALLOW IN    Anywhere
`
	if got, ok := SSHSources(restricted, "22"); !ok || !reflect.DeepEqual(got, []string{"198.51.100.4", "203.0.113.0/24"}) {
		t.Errorf("restricted: %v %v", got, ok)
	}
	if got, ok := SSHSources(restricted, "2222"); ok || got != nil {
		t.Errorf("other port: %v %v", got, ok)
	}
}
