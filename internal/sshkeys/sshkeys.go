// Package sshkeys reads, checks and edits authorized_keys content: the part
// of getting back into a server that doesn't need the server.
//
// Keys are identified by their SHA256 fingerprint, the same string sshd logs
// on every publickey login ("Accepted publickey for deploy from 203.0.113.7
// port 51234 ssh2: ED25519 SHA256:..."). That is what lets a key list say
// when each key was last used, which is how the key of a lost machine is told
// apart from the one CI deploys with.
package sshkeys

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Key is one public key, as it appears on an authorized_keys line.
type Key struct {
	Options     string // "" or the options before the key type, e.g. no-port-forwarding
	Type        string // ssh-ed25519, ssh-rsa, ...
	Blob        string // base64, as written
	Comment     string
	Fingerprint string // SHA256:... as ssh-keygen -l and sshd's log print it
	Line        string // the line as it was
}

// Label is how a key is named to a person: its comment, or failing that its type.
func (k Key) Label() string {
	if k.Comment != "" {
		return k.Comment
	}
	return k.Type + " key (no comment)"
}

var keyTypes = map[string]bool{
	"ssh-ed25519":                        true,
	"ssh-rsa":                            true,
	"ecdsa-sha2-nistp256":                true,
	"ecdsa-sha2-nistp384":                true,
	"ecdsa-sha2-nistp521":                true,
	"sk-ssh-ed25519@openssh.com":         true,
	"sk-ecdsa-sha2-nistp256@openssh.com": true,
	"ssh-dss":                            true,
}

// Weak reports why a key type should no longer be trusted, or "".
func (k Key) Weak() string {
	if k.Type == "ssh-dss" {
		return "DSA keys are disabled by default since OpenSSH 7.0 — this one cannot log in"
	}
	return ""
}

// Parse reads one authorized_keys line. Options may precede the key type, and
// may themselves contain quoted spaces (command="echo hi").
func Parse(line string) (Key, error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return Key{}, errors.New("not a key line")
	}
	fields := splitFields(line)
	for i, f := range fields {
		if !keyTypes[f] {
			continue
		}
		if i+1 >= len(fields) {
			return Key{}, fmt.Errorf("%s with no key data after it", f)
		}
		k := Key{
			Options: strings.Join(fields[:i], " "),
			Type:    f,
			Blob:    fields[i+1],
			Comment: strings.Join(fields[i+2:], " "),
			Line:    line,
		}
		raw, err := base64.StdEncoding.DecodeString(k.Blob)
		if err != nil {
			return Key{}, fmt.Errorf("the key data is not valid base64 — copied with a line break in it?")
		}
		// The blob is a run of length-prefixed fields, the first its own
		// type. Reading all of them catches a paste cut short or two keys
		// glued together, which base64 alone lets through.
		if !wellFormed(raw, k.Type) {
			return Key{}, fmt.Errorf("the key data is not a whole %s key — cut short or damaged when copied?", k.Type)
		}
		sum := sha256.Sum256(raw)
		k.Fingerprint = "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
		return k, nil
	}
	return Key{}, errors.New("no SSH key type (ssh-ed25519, ssh-rsa, ecdsa-sha2-…) on this line")
}

// keyFields is how many length-prefixed fields each key type's blob holds,
// its type name included.
var keyFields = map[string]int{
	"ssh-ed25519":                        2, // type, 32-byte key
	"ssh-rsa":                            3, // type, e, n
	"ecdsa-sha2-nistp256":                3, // type, curve, point
	"ecdsa-sha2-nistp384":                3,
	"ecdsa-sha2-nistp521":                3,
	"sk-ssh-ed25519@openssh.com":         3, // type, key, application
	"sk-ecdsa-sha2-nistp256@openssh.com": 4, // type, curve, point, application
	"ssh-dss":                            5, // type, p, q, g, y
}

func wellFormed(raw []byte, typ string) bool {
	var fields [][]byte
	for len(raw) > 0 {
		if len(raw) < 4 {
			return false
		}
		n := binary.BigEndian.Uint32(raw[:4])
		if uint64(n) > uint64(len(raw)-4) {
			return false
		}
		fields = append(fields, raw[4:4+n])
		raw = raw[4+n:]
	}
	if len(fields) != keyFields[typ] || string(fields[0]) != typ {
		return false
	}
	if typ == "ssh-ed25519" && len(fields[1]) != 32 {
		return false
	}
	return true
}

// splitFields splits on whitespace outside double quotes.
func splitFields(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
			cur.WriteRune(r)
		case (r == ' ' || r == '\t') && !inQuote:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// ParseAll reads every key in content, such as an authorized_keys file or
// https://github.com/<user>.keys, and reports the lines that aren't keys.
// Blank lines and comments are neither.
func ParseAll(content string) (keys []Key, bad []string) {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, err := Parse(line)
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", abbreviate(line), err))
			continue
		}
		keys = append(keys, k)
	}
	return keys, bad
}

func abbreviate(line string) string {
	if len(line) > 40 {
		return line[:37] + "..."
	}
	return line
}

// Merge appends the keys in add that existing doesn't already have (by
// fingerprint, so a re-added key with a different comment is still a
// duplicate) and returns the new content with the keys that were added.
// existing is kept byte for byte, comments and all.
func Merge(existing string, add []Key) (string, []Key) {
	have := map[string]bool{}
	for _, k := range keysIn(existing) {
		have[k.Fingerprint] = true
	}
	var added []Key
	var b strings.Builder
	b.WriteString(existing)
	if existing != "" && !strings.HasSuffix(existing, "\n") {
		b.WriteString("\n")
	}
	for _, k := range add {
		if have[k.Fingerprint] {
			continue
		}
		have[k.Fingerprint] = true
		b.WriteString(k.Line + "\n")
		added = append(added, k)
	}
	return b.String(), added
}

// Remove drops every line whose key has one of fingerprints, keeping every
// other line — comments and keys this can't parse included — as it was. It
// returns the keys removed.
func Remove(existing string, fingerprints []string) (string, []Key) {
	drop := map[string]bool{}
	for _, f := range fingerprints {
		drop[f] = true
	}
	lines := strings.SplitAfter(existing, "\n")
	var b strings.Builder
	var removed []Key
	for _, line := range lines {
		if k, err := Parse(line); err == nil && drop[k.Fingerprint] {
			removed = append(removed, k)
			continue
		}
		b.WriteString(line)
	}
	return b.String(), removed
}

func keysIn(content string) []Key {
	keys, _ := ParseAll(content)
	return keys
}

var githubUser = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9]|-[A-Za-z0-9]){0,38}$`)

// GitHubKeysURL is where GitHub publishes an account's public SSH keys.
func GitHubKeysURL(user string) (string, error) {
	if !githubUser.MatchString(user) {
		return "", fmt.Errorf("%q is not a GitHub username", user)
	}
	return "https://github.com/" + user + ".keys", nil
}

// loginFingerprint matches the end of sshd's "Accepted publickey" line:
// "... port 51234 ssh2: ED25519 SHA256:abc...".
var loginFingerprint = regexp.MustCompile(`^Accepted publickey for (\S+) from (\S+) port \d+ \S+: \S+ (SHA256:[A-Za-z0-9+/]+)`)

// Login is one publickey login read from sshd's log.
type Login struct {
	User, IP, Fingerprint string
}

// ParseLogin reads an sshd log message (the part after "sshd[pid]: ").
func ParseLogin(msg string) (Login, bool) {
	m := loginFingerprint.FindStringSubmatch(msg)
	if m == nil {
		return Login{}, false
	}
	return Login{User: m[1], IP: m[2], Fingerprint: m[3]}, true
}

// SSHSources reads `ufw status` output and returns where inbound connections
// to port are allowed from ("Anywhere" for any address), so a key can be
// added and still be useless because the firewall only lets the old address
// in. ok is false when no rule mentions the port at all.
func SSHSources(ufwStatus, port string) (sources []string, ok bool) {
	seen := map[string]bool{}
	for _, line := range strings.Split(ufwStatus, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		to := fields[0]
		if to != port && to != port+"/tcp" && !strings.HasPrefix(to, port+"/tcp") {
			continue
		}
		// "22/tcp  ALLOW IN  Anywhere", "22/tcp (v6)  LIMIT IN  Anywhere (v6)"
		rest := fields[1:]
		if len(rest) > 0 && rest[0] == "(v6)" {
			rest = rest[1:]
		}
		if len(rest) < 2 || (rest[0] != "ALLOW" && rest[0] != "LIMIT") {
			continue
		}
		from := rest[1:]
		if len(from) > 0 && from[0] == "IN" {
			from = from[1:]
		}
		if len(from) == 0 {
			continue
		}
		src := from[0]
		ok = true
		if !seen[src] {
			seen[src] = true
			sources = append(sources, src)
		}
	}
	return sources, ok
}
