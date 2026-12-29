package bundle

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeBundle(t *testing.T, entries map[string]string, m Manifest) []byte {
	t.Helper()
	src := t.TempDir()
	var buf bytes.Buffer
	w := NewWriter(&buf)
	for name, content := range entries {
		p := filepath.Join(src, strings.ReplaceAll(name, "/", "_"))
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := w.AddFile(name, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(m); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBundleRoundTrip(t *testing.T) {
	m := Manifest{ID: "abc", Created: time.Now().UTC().Truncate(time.Second), Project: "kuniel",
		Database: &Database{Service: "postgres", User: "app", Name: "app", ServerVersionNum: 180001},
		Volumes:  []string{"certbot-certs"}}
	data := writeBundle(t, map[string]string{
		FilesEntry: "files", DatabaseEntry: "PGDMP...", VolumeEntry("certbot-certs"): "certs",
	}, m)

	dir := t.TempDir()
	got, err := Read(bytes.NewReader(data), dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Project != "kuniel" || got.Format != Format || got.Database.ServerVersionNum != 180001 || len(got.Entries) != 3 {
		t.Errorf("manifest = %+v", got)
	}
	b, err := os.ReadFile(filepath.Join(dir, "volumes", "certbot-certs.tar"))
	if err != nil || string(b) != "certs" {
		t.Errorf("volume entry = %q, %v", b, err)
	}
}

func TestBundleCutShortIsRefused(t *testing.T) {
	data := writeBundle(t, map[string]string{DatabaseEntry: strings.Repeat("x", 100000)},
		Manifest{Database: &Database{Name: "app"}})
	for _, n := range []int{len(data) / 2, len(data) - 30} {
		if _, err := Read(bytes.NewReader(data[:n]), t.TempDir()); err == nil {
			t.Errorf("a bundle cut to %d of %d bytes was read", n, len(data))
		}
	}
}

func TestBundleMissingVolumeIsRefused(t *testing.T) {
	data := writeBundle(t, map[string]string{FilesEntry: "f"}, Manifest{Volumes: []string{"certbot-certs"}})
	if _, err := Read(bytes.NewReader(data), t.TempDir()); err == nil || !strings.Contains(err.Error(), "certbot-certs") {
		t.Errorf("err = %v", err)
	}
}

func TestBundleRolesMustMatchTheManifest(t *testing.T) {
	withRoles := &Database{Name: "mis", User: "mis", Roles: []string{"splm_app"}}
	ok := writeBundle(t, map[string]string{DatabaseEntry: "PGDMP", RolesEntry: "CREATE ROLE splm_app;"}, Manifest{Database: withRoles})
	got, err := Read(bytes.NewReader(ok), t.TempDir())
	if err != nil || len(got.Database.Roles) != 1 {
		t.Errorf("a bundle with its roles: %+v, %v", got.Database, err)
	}
	for name, data := range map[string][]byte{
		"roles named, none held": writeBundle(t, map[string]string{DatabaseEntry: "PGDMP"}, Manifest{Database: withRoles}),
		"roles held, none named": writeBundle(t, map[string]string{DatabaseEntry: "PGDMP", RolesEntry: "x"},
			Manifest{Database: &Database{Name: "mis", User: "mis"}}),
	} {
		if _, err := Read(bytes.NewReader(data), t.TempDir()); err == nil {
			t.Errorf("%s: read", name)
		}
	}
}

func TestAddFileRefusesOddNames(t *testing.T) {
	w := NewWriter(&bytes.Buffer{})
	for _, name := range []string{ManifestEntry, "../x", "volumes/../../etc/passwd.tar", "volumes/a/b.tar", "other"} {
		if err := w.AddFile(name, "/dev/null"); err == nil {
			t.Errorf("AddFile(%q) accepted", name)
		}
	}
}

func TestFilesRoundTrip(t *testing.T) {
	src := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(src, ".env.prod"), []byte("APP_DOMAIN=a.test\n"), 0o600))
	must(os.Mkdir(filepath.Join(src, "certs"), 0o700))
	must(os.WriteFile(filepath.Join(src, "certs", "private.pem"), []byte("key"), 0o600))
	must(os.Symlink("private.pem", filepath.Join(src, "certs", "current.pem")))
	must(os.WriteFile(filepath.Join(src, "tracked.txt"), []byte("not in the bundle"), 0o644))
	roots := []string{".env.prod", "certs"}

	tarPath := filepath.Join(t.TempDir(), "files.tar")
	f, err := os.Create(tarPath)
	must(err)
	must(WriteFiles(f, src, roots))
	must(f.Close())

	dst := t.TempDir()
	plan, err := PlanFiles(tarPath, dst, roots)
	must(err)
	if len(plan.Write) != 4 || len(plan.Differ) != 0 || len(plan.Same) != 0 {
		t.Errorf("plan on an empty directory = %+v", plan)
	}
	stamp := "20261229-120000"
	must(RestoreFiles(tarPath, dst, roots, false, stamp))
	if b, _ := os.ReadFile(filepath.Join(dst, "certs", "private.pem")); string(b) != "key" {
		t.Errorf("private.pem = %q", b)
	}
	if fi, _ := os.Stat(filepath.Join(dst, "certs")); fi == nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("certs/ mode = %v", fi)
	}
	if link, _ := os.Readlink(filepath.Join(dst, "certs", "current.pem")); link != "private.pem" {
		t.Errorf("symlink = %q", link)
	}
	if _, err := os.Stat(filepath.Join(dst, "tracked.txt")); err == nil {
		t.Error("a file outside the roots was restored")
	}

	// Again: everything is the same, so nothing differs.
	plan, err = PlanFiles(tarPath, dst, roots)
	must(err)
	if len(plan.Same) != 4 || len(plan.Differ) != 0 {
		t.Errorf("plan after restoring = %+v", plan)
	}
	must(RestoreFiles(tarPath, dst, roots, false, stamp))

	// A file that differs is refused, and with replace moved aside.
	must(os.WriteFile(filepath.Join(dst, ".env.prod"), []byte("APP_DOMAIN=other.test\n"), 0o600))
	plan, err = PlanFiles(tarPath, dst, roots)
	must(err)
	if len(plan.Differ) != 1 || plan.Differ[0] != ".env.prod" {
		t.Errorf("plan with a changed file = %+v", plan)
	}
	if err := RestoreFiles(tarPath, dst, roots, false, stamp); err == nil {
		t.Error("a differing file was overwritten without replace")
	}
	must(RestoreFiles(tarPath, dst, roots, true, stamp))
	if b, _ := os.ReadFile(filepath.Join(dst, ".env.prod.bak."+stamp)); string(b) != "APP_DOMAIN=other.test\n" {
		t.Errorf("the replaced file wasn't kept: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, ".env.prod")); string(b) != "APP_DOMAIN=a.test\n" {
		t.Errorf(".env.prod = %q", b)
	}
}

func TestFilesRefusesWritingThroughASymlink(t *testing.T) {
	outside := t.TempDir()
	dst := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dst, "certs")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "certs/private.pem", Typeflag: tar.TypeReg, Mode: 0o600, Size: 3})
	_, _ = tw.Write([]byte("key"))
	_ = tw.Close()
	tarPath := filepath.Join(t.TempDir(), "files.tar")
	if err := os.WriteFile(tarPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreFiles(tarPath, dst, []string{"certs"}, true, "x"); err == nil {
		t.Error("wrote through a symlink")
	}
	if _, err := os.Stat(filepath.Join(outside, "private.pem")); err == nil {
		t.Error("a file landed outside the directory")
	}
}

func TestUnderRoots(t *testing.T) {
	roots := []string{".env.prod", "certs"}
	for name, want := range map[string]bool{
		".env.prod": true, "certs": true, "certs/private.pem": true,
		"certsx": false, "../certs": false, "certs/../../x": false, "/etc/passwd": false, "": false, "src/x": false,
	} {
		if got := underRoots(name, roots); got != want {
			t.Errorf("underRoots(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestRepoOf(t *testing.T) {
	for url, want := range map[string]string{
		"git@github.com:lahat-m/kuniel.git":               "lahat-m/kuniel",
		"git@github-lahat-m_kuniel:lahat-m/kuniel.git":    "lahat-m/kuniel",
		"https://github.com/Lahat-M/Kuniel":               "lahat-m/kuniel",
		"https://github.com/lahat-m/kuniel.git/":          "lahat-m/kuniel",
		"ssh://git@github.com/lahat-m/mastfoundation.git": "lahat-m/mastfoundation",
		"":       "",
		"kuniel": "",
	} {
		if got := RepoOf(url); got != want {
			t.Errorf("RepoOf(%q) = %q, want %q", url, got, want)
		}
	}
}

func TestCountCopyRows(t *testing.T) {
	script := `--
-- PostgreSQL database dump
--
SET statement_timeout = 0;

COPY public.users (id, email, bio) FROM stdin;
1	a@example.com	line one\nline two
2	b@example.com	\N
\.


COPY public."Order Items" (id) FROM stdin;
\.


COPY "my schema".t  FROM stdin;
1
\.

SELECT pg_catalog.setval('public.users_id_seq', 2, true);
`
	got, err := CountCopyRows(strings.NewReader(script))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"public.users": 2, `public."Order Items"`: 0, `"my schema".t`: 1}
	if len(got) != len(want) {
		t.Errorf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %d rows, want %d (all: %v)", k, got[k], v, got)
		}
	}

	if _, err := CountCopyRows(strings.NewReader("COPY public.t (a) FROM stdin;\n1\n")); err == nil {
		t.Error("data cut short was counted")
	}
}

func TestMajorOf(t *testing.T) {
	for n, want := range map[int]int{180001: 18, 170006: 17, 100023: 10, 90624: 9} {
		if got := MajorOf(n); got != want {
			t.Errorf("MajorOf(%d) = %d, want %d", n, got, want)
		}
	}
}
