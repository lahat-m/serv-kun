package deploykey

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
)

// The pins are only worth anything if they are GitHub's keys. These are the
// fingerprints GitHub publishes; a typo in one character of a key line
// changes its fingerprint completely.
func TestPinnedHostKeysMatchGitHubsPublishedFingerprints(t *testing.T) {
	want := map[string]string{
		"ssh-ed25519":         "SHA256:+DiY3wvvV6TuJJhbpZisF/zLDA0zPMSvHdkr4UvCOqU",
		"ecdsa-sha2-nistp256": "SHA256:p2QAMXNIC1TJYWeIOttrVc98/R1BUFWu3/LiyKgUfQM",
		"ssh-rsa":             "SHA256:uNiVztksCsDhcc0u9e8BujQXVUpKZIDTMczCvj3tD2s",
	}

	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(GitHubKnownHosts), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != "github.com" {
			t.Fatalf("malformed known_hosts line: %q", line)
		}
		blob, err := base64.StdEncoding.DecodeString(f[2])
		if err != nil {
			t.Fatalf("%s key isn't valid base64: %v", f[1], err)
		}
		sum := sha256.Sum256(blob)
		got[f[1]] = "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
	}

	for typ, fp := range want {
		if got[typ] != fp {
			t.Errorf("%s pin has fingerprint %q, GitHub publishes %q", typ, got[typ], fp)
		}
	}
	if len(got) != len(want) {
		t.Errorf("pinned %d keys, want %d", len(got), len(want))
	}
}

func TestParseRepoAcceptsTheFormsPeoplePaste(t *testing.T) {
	want := Repo{Owner: "lahat-m", Name: "kuniel"}
	for _, in := range []string{
		"lahat-m/kuniel",
		"lahat-m/kuniel.git",
		" lahat-m/kuniel ",
		"github.com/lahat-m/kuniel",
		"https://github.com/lahat-m/kuniel",
		"https://github.com/lahat-m/kuniel/",
		"https://github.com/lahat-m/kuniel.git",
		"git@github.com:lahat-m/kuniel.git",
		"ssh://git@github.com/lahat-m/kuniel.git",
		"ssh://git@github.com:22/lahat-m/kuniel.git",
		"git@github-lahat-m_kuniel:lahat-m/kuniel.git", // our own alias URL
	} {
		got, err := ParseRepo(in)
		if err != nil {
			t.Errorf("ParseRepo(%q) failed: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("ParseRepo(%q) = %+v, want %+v", in, got, want)
		}
	}
}

func TestParseRepoRejectsWhatIsNotAGitHubRepo(t *testing.T) {
	for _, in := range []string{
		"",
		"kuniel",
		"lahat-m/kuniel/tree/main",
		"https://gitlab.com/lahat-m/kuniel.git",
		"git@gitlab.com:lahat-m/kuniel.git",
		"-lahat/kuniel",
		"lahat--m/kuniel",
		"lahat-m/kun iel",
		"lahat-m/..",
		"lahat-m/kuniel;rm -rf /",
	} {
		if r, err := ParseRepo(in); err == nil {
			t.Errorf("ParseRepo(%q) = %+v, want an error", in, r)
		}
	}
}

// GitHub won't attach one deploy key to two repositories, so two repos must
// never share a key path or alias — including pairs that only differ in
// where the hyphen falls.
func TestEachRepoGetsItsOwnAliasAndKey(t *testing.T) {
	a := Repo{Owner: "lahat-m", Name: "kuniel"}
	b := Repo{Owner: "lahat", Name: "m-kuniel"}
	if a.Alias() == b.Alias() {
		t.Errorf("%s and %s share alias %q", a.Slug(), b.Slug(), a.Alias())
	}
	if a.KeyPath("/x") == b.KeyPath("/x") {
		t.Errorf("%s and %s share key path %q", a.Slug(), b.Slug(), a.KeyPath("/x"))
	}
}

// git reads "host:path" as scp-style SSH only when no slash precedes the
// colon; otherwise it is a local path and the clone fails confusingly.
func TestCloneURLIsReadAsSSHByGit(t *testing.T) {
	url := Repo{Owner: "lahat-m", Name: "mastfoundation"}.CloneURL()
	host, _, ok := strings.Cut(url, ":")
	if !ok || strings.Contains(host, "/") {
		t.Fatalf("CloneURL %q would be read by git as a local path", url)
	}
	if url != "git@github-lahat-m_mastfoundation:lahat-m/mastfoundation.git" {
		t.Errorf("CloneURL = %q", url)
	}
}

func TestUpsertBlockGoesBeforeTheFirstHostAndAfterGlobalOptions(t *testing.T) {
	r := Repo{Owner: "lahat-m", Name: "kuniel"}
	block := ConfigBlock(r, "/home/u/.ssh/deploy_lahat-m_kuniel", "/home/u/.ssh/kh")
	existing := "ServerAliveInterval 60\n\nHost *\n    IdentityFile ~/.ssh/personal\n"

	got := UpsertBlock(existing, r, block)

	global := strings.Index(got, "ServerAliveInterval")
	ours := strings.Index(got, "Host "+r.Alias())
	wildcard := strings.Index(got, "Host *")
	if !(global < ours && ours < wildcard) {
		t.Errorf("want global options, then our block, then Host *; got:\n%s", got)
	}
}

func TestUpsertBlockAppendsWhenThereIsNoHostSection(t *testing.T) {
	r := Repo{Owner: "lahat-m", Name: "kuniel"}
	block := ConfigBlock(r, "/k", "/kh")
	got := UpsertBlock("ServerAliveInterval 60", r, block)
	if !strings.HasPrefix(got, "ServerAliveInterval 60\n\n") || !strings.HasSuffix(got, block) {
		t.Errorf("unexpected result:\n%s", got)
	}
	if got := UpsertBlock("", r, block); got != block {
		t.Errorf("empty config: got %q, want just the block", got)
	}
}

// A re-run must replace its own block, not stack a second copy, and must not
// touch anything around it.
func TestUpsertBlockIsIdempotentAndLeavesNeighboursAlone(t *testing.T) {
	r := Repo{Owner: "lahat-m", Name: "kuniel"}
	other := Repo{Owner: "lahat-m", Name: "serv-kun"}
	cfg := UpsertBlock("Host *\n    ServerAliveInterval 60\n", r, ConfigBlock(r, "/old", "/kh"))
	cfg = UpsertBlock(cfg, other, ConfigBlock(other, "/other", "/kh"))

	again := UpsertBlock(cfg, r, ConfigBlock(r, "/new", "/kh"))

	if strings.Count(again, "Host "+r.Alias()) != 1 {
		t.Errorf("block duplicated:\n%s", again)
	}
	if strings.Contains(again, "/old") || !strings.Contains(again, "/new") {
		t.Errorf("block not replaced:\n%s", again)
	}
	if !strings.Contains(again, "IdentityFile /other") || !strings.Contains(again, "ServerAliveInterval 60") {
		t.Errorf("neighbouring config lost:\n%s", again)
	}
	if UpsertBlock(again, r, ConfigBlock(r, "/new", "/kh")) != again {
		t.Error("re-applying the same block changed the file")
	}
}

func TestClassify(t *testing.T) {
	r := Repo{Owner: "lahat-m", Name: "mastfoundation"}
	cases := []struct {
		out  string
		want Status
	}{
		{"Hi lahat-m/mastfoundation! You've successfully authenticated, but GitHub does not provide shell access.", OK},
		{"Hi Lahat-M/MastFoundation! You've successfully authenticated, but GitHub does not provide shell access.", OK},
		{"Hi lahat-m! You've successfully authenticated, but GitHub does not provide shell access.", AccountKey},
		{"Hi lahat-m/kuniel! You've successfully authenticated, but GitHub does not provide shell access.", WrongRepo},
		{"git@github.com: Permission denied (publickey).", NotAdded},
		{"Host key verification failed.", HostKey},
		{"ssh: Could not resolve hostname github.com: Temporary failure in name resolution", Network},
		{"ssh: connect to host github.com port 22: Connection timed out", Network},
		{"something else entirely", Unknown},
	}
	for _, c := range cases {
		if got, _ := Classify(r, c.out); got != c.want {
			t.Errorf("Classify(%q) = %v, want %v", c.out, got, c.want)
		}
	}
}

func TestOriginURL(t *testing.T) {
	cfg := `[core]
	repositoryformatversion = 0
[remote "upstream"]
	url = https://example.com/wrong.git
[remote "origin"]
	url = git@github.com:lahat-m/kuniel.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[branch "main"]
	remote = origin
`
	if got := OriginURL(cfg); got != "git@github.com:lahat-m/kuniel.git" {
		t.Errorf("OriginURL = %q", got)
	}
	if got := OriginURL("[core]\n\tbare = false\n"); got != "" {
		t.Errorf("OriginURL with no origin = %q, want empty", got)
	}
}
