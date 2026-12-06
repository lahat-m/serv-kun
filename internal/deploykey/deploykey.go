// Package deploykey gives a server read access to one GitHub repository
// through a key of its own: a per-repo SSH key, a Host alias that selects it,
// and GitHub's host keys pinned so the first connection is checked rather
// than trusted.
package deploykey

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// GitHubKnownHosts are GitHub's SSH host keys, as published at
// https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/githubs-ssh-key-fingerprints
//
// Pinning them is what replaces the "authenticity of host 'github.com' can't
// be established … yes" prompt — a question nobody answers with anything but
// yes, so it checks nothing. With these written and StrictHostKeyChecking on,
// a man-in-the-middle is refused instead of remembered. If GitHub ever rotates
// a key, connections fail with "Host key verification failed" until serv-kun
// is updated; deploykey_test.go checks these against the published
// fingerprints.
const GitHubKnownHosts = `github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl
github.com ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBEmKSENjQEezOmxkZMy7opKgwFB9nkt5YRrYMjNuG5N87uRgg6CLrbo5wAdT/y6v0mKV0U2w0WZ2YB/++Tpockg=
github.com ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQCj7ndNxQowgcQnjshcLrqPEiiphnt+VTTvDP6mHBL9j1aNUkY4Ue1gvwnGLVlOhGeYrnZaMgRK6+PKCUXaDbC7qtbW8gIkhL7aGCsOr/C56SJMy/BCZfxd1nWzAOxSDPgVsmerOBYfNqltV9/hWCqBywINIR+5dIg6JTJ72pcEpEjcYgXkE2YEFXV1JHnsKgbLWNlhScqb2UmyRkQyytRLtL+38TGxkxCflmO+5Z8CSSNY7GidjMIZ7Q4zMjA2n1nGrlTDkzwDCsw+wqFPGQA179cnfGWOWRVruj16z6XyvxvjJwbz0wQZ75XK5tKSb7FNyeIEs4TT4jk+S4dhPeAUC5y+bDYirYgM4GC7uEnztnZyaVWQ7B381AK4Qdrwt51ZqExKbQpTUNn+EjqoTwvqNj4kqx5QUCI0ThS/YkOxJCXmPUWZbhjpCg56i+2aB6CmK2JGhn57K5mj0MNdBXA4/WnwH6XoPWJzK5Nyu2zB3nAZp+S5hpQs+p1vN1/wsjk=
`

// KnownHostsFile is the file, inside the user's ~/.ssh, that holds
// GitHubKnownHosts. It is serv-kun's alone and rewritten on every run, so the
// user's own known_hosts is never edited.
const KnownHostsFile = "serv-kun_github_known_hosts"

// Repo is a GitHub repository.
type Repo struct {
	Owner string
	Name  string
}

// GitHub's own rules: owners are alphanumerics and single inner hyphens, at
// most 39 characters; repository names are alphanumerics, '.', '_' and '-'.
var (
	ownerRe = regexp.MustCompile(`^[A-Za-z0-9](?:-?[A-Za-z0-9]){0,38}$`)
	nameRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// ParseRepo accepts the forms people actually paste: owner/name, an HTTPS
// URL, an scp-style or ssh:// URL, with or without .git — and the alias URL
// this package writes, so an existing checkout can be recognised.
func ParseRepo(s string) (Repo, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Repo{}, errors.New("a repository is required, e.g. lahat-m/kuniel")
	}

	path, ok := repoPath(s)
	if !ok {
		return Repo{}, fmt.Errorf("%q isn't a GitHub repository — expected owner/name or a github.com URL", s)
	}

	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	owner, name, found := strings.Cut(path, "/")
	if !found || strings.Contains(name, "/") {
		return Repo{}, fmt.Errorf("%q isn't a GitHub repository — expected owner/name", s)
	}
	if !ownerRe.MatchString(owner) {
		return Repo{}, fmt.Errorf("%q isn't a valid GitHub owner name", owner)
	}
	if !nameRe.MatchString(name) || name == "." || name == ".." {
		return Repo{}, fmt.Errorf("%q isn't a valid GitHub repository name", name)
	}
	return Repo{Owner: owner, Name: name}, nil
}

// repoPath extracts the owner/name part of s, reporting false when s names a
// host other than GitHub.
func repoPath(s string) (string, bool) {
	for _, prefix := range []string{"https://", "http://", "ssh://", "git+ssh://"} {
		if rest, ok := strings.CutPrefix(s, prefix); ok {
			host, path, _ := strings.Cut(rest, "/")
			host = host[strings.LastIndex(host, "@")+1:]
			if h, _, ok := strings.Cut(host, ":"); ok { // ssh://git@github.com:22/…
				host = h
			}
			return path, isGitHubHost(host)
		}
	}

	// scp-style: [user@]host:owner/name. git only reads it that way when no
	// slash comes before the first colon.
	if colon := strings.Index(s, ":"); colon > 0 && !strings.Contains(s[:colon], "/") {
		host := s[:colon]
		host = host[strings.LastIndex(host, "@")+1:]
		return s[colon+1:], isGitHubHost(host)
	}

	return strings.TrimPrefix(s, "github.com/"), true
}

func isGitHubHost(host string) bool {
	host = strings.ToLower(host)
	return host == "github.com" || host == "www.github.com" || strings.HasPrefix(host, aliasPrefix)
}

// Slug is owner/name, the form GitHub greets a deploy key with.
func (r Repo) Slug() string { return r.Owner + "/" + r.Name }

const aliasPrefix = "github-"

// id is the lowercase owner_name used in the alias and key filename. GitHub
// owners cannot contain '_', so the first '_' always splits the two — the
// obvious hyphen would make lahat-m/kuniel and lahat/m-kuniel the same key.
func (r Repo) id() string { return strings.ToLower(r.Owner + "_" + r.Name) }

// Alias is the ssh Host this repo is reached through. Every repo gets its own
// because GitHub refuses to attach one deploy key to a second repository: a
// server with two projects needs two keys, and ssh needs a different host
// name to know which one to offer.
func (r Repo) Alias() string { return aliasPrefix + r.id() }

// KeyPath is where the repo's private key lives in sshDir.
func (r Repo) KeyPath(sshDir string) string {
	return filepath.Join(sshDir, "deploy_"+r.id())
}

// CloneURL goes through Alias, so plain `git pull` picks up the right key.
func (r Repo) CloneURL() string {
	return "git@" + r.Alias() + ":" + r.Owner + "/" + r.Name + ".git"
}

// AddKeyURL is the page a deploy key is added on.
func (r Repo) AddKeyURL() string {
	return "https://github.com/" + r.Owner + "/" + r.Name + "/settings/keys/new"
}

// Same reports whether other names this repository. GitHub treats names
// case-insensitively.
func (r Repo) Same(other Repo) bool {
	return strings.EqualFold(r.Owner, other.Owner) && strings.EqualFold(r.Name, other.Name)
}

const markerPrefix = "# >>> serv-kun deploy key: "

func blockMarkers(r Repo) (begin, end string) {
	return markerPrefix + strings.ToLower(r.Slug()),
		"# <<< serv-kun deploy key: " + strings.ToLower(r.Slug())
}

// ConfigBlock is the ~/.ssh/config entry for r.
//
// IdentitiesOnly keeps ssh from offering every key in an agent first —
// GitHub accepts the first key it recognises, so an account key offered ahead
// of this one would authenticate as the wrong identity. The known-hosts file
// is named explicitly so the pins apply whatever the user's own file holds.
func ConfigBlock(r Repo, keyPath, knownHostsPath string) string {
	begin, end := blockMarkers(r)
	return fmt.Sprintf(`%s
Host %s
    HostName github.com
    User git
    IdentityFile %s
    IdentitiesOnly yes
    UserKnownHostsFile %s
    StrictHostKeyChecking yes
%s
`, begin, r.Alias(), keyPath, knownHostsPath, end)
}

// UpsertBlock returns config with r's block set to block: replaced in place if
// a previous run wrote one, inserted otherwise. Everything else in the file is
// left exactly as it was.
//
// A new block goes in front of the first Host or Match line. ssh keeps the
// first value it obtains for each keyword, so a block placed after a user's
// `Host *` would lose to it — its UserKnownHostsFile would discard the pins,
// and an IdentityFile there would be offered ahead of the deploy key. It goes
// no higher than that line, though: options above the first Host apply to
// every host, and a Host line inserted above them would claim them for this
// alias alone.
func UpsertBlock(config string, r Repo, block string) string {
	begin, end := blockMarkers(r)
	if i := strings.Index(config, begin); i >= 0 {
		if j := strings.Index(config[i:], end); j >= 0 {
			after := config[i+j+len(end):]
			after = strings.TrimPrefix(after, "\n")
			return config[:i] + block + after
		}
	}

	if at := firstSectionOffset(config); at >= 0 {
		return config[:at] + block + "\n" + config[at:]
	}

	if config != "" && !strings.HasSuffix(config, "\n") {
		config += "\n"
	}
	if config != "" {
		config += "\n"
	}
	return config + block
}

// firstSectionOffset is the byte offset of the first line opening a Host or
// Match section, or -1 if there is none. One of this package's own begin
// markers counts as opening a section: it sits directly above its Host line,
// and a second repo's block inserted between the two would split the first
// one's markers apart.
func firstSectionOffset(config string) int {
	offset := 0
	for _, line := range strings.SplitAfter(config, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), markerPrefix) {
			return offset
		}
		fields := strings.Fields(line)
		if len(fields) > 0 {
			kw := strings.ToLower(strings.SplitN(fields[0], "=", 2)[0])
			if kw == "host" || kw == "match" {
				return offset
			}
		}
		offset += len(line)
	}
	return -1
}

// Status is what an `ssh -T` against GitHub reported.
type Status int

const (
	// OK: GitHub accepted the key as this repository's deploy key.
	OK Status = iota
	// AccountKey: the key works, but it was added to a user account rather
	// than the repository, so it reaches everything that account can.
	AccountKey
	// WrongRepo: the key is a deploy key for a different repository.
	WrongRepo
	// NotAdded: GitHub doesn't recognise the key yet.
	NotAdded
	// HostKey: github.com presented a key other than the pinned ones.
	HostKey
	// Network: github.com couldn't be reached over SSH at all.
	Network
	// Unknown: anything else; the raw output says what.
	Unknown
)

var greetingRe = regexp.MustCompile(`Hi ([^!\s]+)! You've successfully authenticated`)

// Classify reads the output of `ssh -T git@<alias>`. GitHub always exits 1 on
// that command — it offers no shell — so the exit status says nothing and the
// text has to.
func Classify(r Repo, output string) (Status, string) {
	if m := greetingRe.FindStringSubmatch(output); m != nil {
		who := m[1]
		switch {
		case strings.EqualFold(who, r.Slug()):
			return OK, who
		case !strings.Contains(who, "/"):
			return AccountKey, who
		default:
			return WrongRepo, who
		}
	}

	switch {
	case strings.Contains(output, "Host key verification failed"),
		strings.Contains(output, "REMOTE HOST IDENTIFICATION HAS CHANGED"):
		return HostKey, ""
	case strings.Contains(output, "Permission denied (publickey)"):
		return NotAdded, ""
	case strings.Contains(output, "Could not resolve hostname"),
		strings.Contains(output, "Connection timed out"),
		strings.Contains(output, "Network is unreachable"),
		strings.Contains(output, "Connection refused"),
		strings.Contains(output, "No route to host"):
		return Network, ""
	}
	return Unknown, ""
}

// OriginURL returns remote.origin.url from the text of a .git/config.
//
// Parsed rather than asked of git: this runs as root against a checkout owned
// by someone else, which git refuses to touch ("detected dubious ownership")
// unless told otherwise — and saying otherwise means writing to root's global
// config, for the sake of reading one line.
func OriginURL(gitConfig string) string {
	inOrigin := false
	for _, line := range strings.Split(gitConfig, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inOrigin = strings.EqualFold(strings.Join(strings.Fields(line), " "), `[remote "origin"]`)
			continue
		}
		if !inOrigin {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "url") {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
