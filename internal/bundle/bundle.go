// Package bundle is the file `springboot export` writes and `springboot
// import` reads: everything a stack has on its server that its repository
// doesn't — the env file, files such as the app's JWT keys, the database and
// the volumes that matter — to move it to another server.
//
// A bundle is a gzipped tar of a few flat entries, the manifest last. The
// manifest holds every other entry's SHA-256, so a bundle cut short on the
// way (a dropped connection, a full disk) is refused whole rather than
// imported in part.
package bundle

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Format is the version of the layout; Read refuses a newer one.
const Format = 1

// Entry names.
const (
	ManifestEntry = "manifest.json"
	FilesEntry    = "files.tar"
	DatabaseEntry = "database.dump"
	// RolesEntry is pg_dumpall --roles-only of the source cluster, there when
	// it has roles besides the database's owner.
	RolesEntry = "roles.sql"
)

// VolumeEntry is the entry holding compose volume key's contents.
func VolumeEntry(key string) string { return "volumes/" + key + ".tar" }

var entryName = regexp.MustCompile(`^(manifest\.json|files\.tar|database\.dump|roles\.sql|volumes/[A-Za-z0-9][A-Za-z0-9_.-]*\.tar)$`)

// Manifest describes a bundle.
type Manifest struct {
	Format  int       `json:"format"`
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	ServKun string    `json:"serv_kun"`
	Host    string    `json:"host"`
	Project string    `json:"project"`
	Dir     string    `json:"dir"`
	// Repo is owner/name of the checkout's origin, "" when it has none.
	Repo    string `json:"repo,omitempty"`
	Domain  string `json:"domain,omitempty"`
	EnvFile string `json:"env_file"`
	// Files are the paths files.tar holds, relative to the project
	// directory: the env file, and whatever the services mount from the
	// directory that git doesn't track.
	Files    []string  `json:"files"`
	Database *Database `json:"database,omitempty"`
	// Volumes are the compose volume keys that have an entry.
	Volumes []string `json:"volumes,omitempty"`
	// DBSettings are ALTER DATABASE/ROLE ... SET settings, which a dump of
	// one database doesn't carry.
	DBSettings []string `json:"db_settings,omitempty"`
	AppStopped bool     `json:"app_stopped"`
	// Entries maps every other entry to its SHA-256.
	Entries map[string]string `json:"entries"`
}

// Database is the dumped database.
type Database struct {
	Service string `json:"service"`
	User    string `json:"user"`
	Name    string `json:"name"`
	// ServerVersionNum is the source's server_version_num, such as 180001.
	ServerVersionNum int `json:"server_version_num"`
	// Roles are the cluster's roles besides User, which RolesEntry creates.
	Roles []string `json:"roles,omitempty"`
}

// NewID returns a random bundle ID.
func NewID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Writer writes a bundle.
type Writer struct {
	gz      *gzip.Writer
	tw      *tar.Writer
	entries map[string]string
}

// NewWriter starts a bundle on w.
func NewWriter(w io.Writer) *Writer {
	gz := gzip.NewWriter(w)
	return &Writer{gz: gz, tw: tar.NewWriter(gz), entries: map[string]string{}}
}

// AddFile adds the file at src as entry name.
func (w *Writer) AddFile(name, src string) error {
	if !entryName.MatchString(name) || name == ManifestEntry {
		return fmt.Errorf("bundle: bad entry name %q", name)
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := w.tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: fi.Size(), ModTime: fi.ModTime(),
		Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(w.tw, h), f); err != nil {
		return fmt.Errorf("bundle %s: %w", name, err)
	}
	w.entries[name] = hex.EncodeToString(h.Sum(nil))
	return nil
}

// Close writes the manifest, with the entries' checksums, and ends the
// bundle. It does not close the underlying writer.
func (w *Writer) Close(m Manifest) error {
	m.Format = Format
	m.Entries = w.entries
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := w.tw.WriteHeader(&tar.Header{Name: ManifestEntry, Mode: 0o600, Size: int64(len(data)),
		ModTime: m.Created, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
		return err
	}
	if _, err := w.tw.Write(data); err != nil {
		return err
	}
	if err := w.tw.Close(); err != nil {
		return err
	}
	return w.gz.Close()
}

// Read unpacks the bundle in r into dir, which must exist and be empty, and
// returns its manifest once every entry has checked out. Paths of the
// entries are under dir by their names.
func Read(r io.Reader, dir string) (Manifest, error) {
	var m Manifest
	gz, err := gzip.NewReader(bufio.NewReader(r))
	if err != nil {
		return m, fmt.Errorf("not a serv-kun bundle: %w", err)
	}
	tr := tar.NewReader(gz)
	sums := map[string]string{}
	var manifest []byte
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return m, fmt.Errorf("the bundle is cut short or damaged: %w", err)
		}
		if !entryName.MatchString(hdr.Name) || hdr.Typeflag != tar.TypeReg {
			return m, fmt.Errorf("not a serv-kun bundle: unexpected entry %q", hdr.Name)
		}
		if _, dup := sums[hdr.Name]; dup || (hdr.Name == ManifestEntry && manifest != nil) {
			return m, fmt.Errorf("not a serv-kun bundle: %q twice", hdr.Name)
		}
		if hdr.Name == ManifestEntry {
			if manifest, err = io.ReadAll(io.LimitReader(tr, 1<<20)); err != nil {
				return m, fmt.Errorf("the bundle is cut short or damaged: %w", err)
			}
			continue
		}
		dst := filepath.Join(dir, filepath.FromSlash(hdr.Name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return m, err
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return m, err
		}
		h := sha256.New()
		_, err = io.Copy(io.MultiWriter(f, h), tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return m, fmt.Errorf("the bundle is cut short or damaged (%s): %w", hdr.Name, err)
		}
		sums[hdr.Name] = hex.EncodeToString(h.Sum(nil))
	}
	// Drain, so a sender that is still writing gets to finish.
	_, _ = io.Copy(io.Discard, r)
	if manifest == nil {
		return m, errors.New("the bundle is cut short: it has no manifest, which comes last")
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return m, fmt.Errorf("the bundle's manifest: %w", err)
	}
	if m.Format > Format {
		return m, fmt.Errorf("the bundle is format %d, newer than this serv-kun reads (%d) — update serv-kun here", m.Format, Format)
	}
	for name, want := range m.Entries {
		got, ok := sums[name]
		switch {
		case !ok:
			return m, fmt.Errorf("the bundle is missing %s", name)
		case got != want:
			return m, fmt.Errorf("%s in the bundle is damaged: its checksum doesn't match", name)
		}
	}
	for name := range sums {
		if _, ok := m.Entries[name]; !ok {
			return m, fmt.Errorf("not a serv-kun bundle: %s isn't in its manifest", name)
		}
	}
	if m.Database != nil {
		if _, ok := sums[DatabaseEntry]; !ok {
			return m, errors.New("the bundle names a database but holds no dump")
		}
		if _, ok := sums[RolesEntry]; ok != (len(m.Database.Roles) > 0) {
			return m, errors.New("the bundle's roles and its manifest don't agree")
		}
	}
	for _, v := range m.Volumes {
		if _, ok := sums[VolumeEntry(v)]; !ok {
			return m, fmt.Errorf("the bundle is missing volume %s", v)
		}
	}
	return m, nil
}

// ── files.tar ───────────────────────────────────────────────────────────

// WriteFiles writes a tar of roots — paths relative to dir, files or
// directories — to w, keeping modes, numeric owners and symlinks as they
// are. Sockets and the like are left out.
func WriteFiles(w io.Writer, dir string, roots []string) error {
	tw := tar.NewWriter(w)
	for _, root := range roots {
		err := filepath.WalkDir(filepath.Join(dir, root), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fi, err := os.Lstat(p)
			if err != nil {
				return err
			}
			link := ""
			switch {
			case fi.Mode().IsRegular(), fi.IsDir():
			case fi.Mode()&fs.ModeSymlink != 0:
				if link, err = os.Readlink(p); err != nil {
					return err
				}
			default:
				return nil
			}
			hdr, err := tar.FileInfoHeader(fi, link)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			hdr.Name = filepath.ToSlash(rel)
			hdr.Uname, hdr.Gname = "", ""
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				hdr.Uid, hdr.Gid = int(st.Uid), int(st.Gid)
			}
			hdr.Format = tar.FormatPAX
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if fi.Mode().IsRegular() {
				f, err := os.Open(p)
				if err != nil {
					return err
				}
				defer f.Close()
				if _, err := io.Copy(tw, f); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

// FilePlan is what restoring a files.tar into a directory would do.
type FilePlan struct {
	Write []string // paths that are new or will be replaced
	Same  []string // paths already as the bundle has them
	// Differ are paths that exist with other contents; Restore replaces
	// them only when told to.
	Differ []string
}

// PlanFiles reads the files.tar at tarPath against dir. roots are the paths
// the manifest says it holds; an entry outside them is refused.
func PlanFiles(tarPath, dir string, roots []string) (FilePlan, error) {
	var plan FilePlan
	err := walkFiles(tarPath, roots, func(hdr *tar.Header, name string, r io.Reader) error {
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := noSymlinkBelow(dir, dst); err != nil {
			return err
		}
		fi, err := os.Lstat(dst)
		if errors.Is(err, fs.ErrNotExist) {
			plan.Write = append(plan.Write, name)
			return nil
		}
		if err != nil {
			return err
		}
		same := false
		switch hdr.Typeflag {
		case tar.TypeDir:
			same = fi.IsDir()
		case tar.TypeSymlink:
			if fi.Mode()&fs.ModeSymlink != 0 {
				link, err := os.Readlink(dst)
				same = err == nil && link == hdr.Linkname
			}
		case tar.TypeReg:
			if fi.Mode().IsRegular() && fi.Size() == hdr.Size {
				same, err = sameContent(dst, r)
				if err != nil {
					return err
				}
			}
		}
		if same {
			plan.Same = append(plan.Same, name)
		} else {
			plan.Differ = append(plan.Differ, name)
			plan.Write = append(plan.Write, name)
		}
		return nil
	})
	return plan, err
}

// RestoreFiles writes the files.tar at tarPath into dir: entries that are
// missing, and — with replace — those that differ, each moved aside to
// <path>.bak.<stamp> first. Modes and numeric owners are set on everything,
// the files already the same included.
func RestoreFiles(tarPath, dir string, roots []string, replace bool, stamp string) error {
	type dirMeta struct {
		path     string
		mode     fs.FileMode
		uid, gid int
	}
	var dirs []dirMeta
	err := walkFiles(tarPath, roots, func(hdr *tar.Header, name string, r io.Reader) error {
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := noSymlinkBelow(dir, dst); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		fi, statErr := os.Lstat(dst)
		exists := statErr == nil
		switch hdr.Typeflag {
		case tar.TypeDir:
			if exists && !fi.IsDir() {
				if !replace {
					return fmt.Errorf("%s is in the way", dst)
				}
				if err := os.Rename(dst, dst+".bak."+stamp); err != nil {
					return err
				}
			}
			if err := os.MkdirAll(dst, 0o700); err != nil {
				return err
			}
			dirs = append(dirs, dirMeta{dst, fs.FileMode(hdr.Mode).Perm(), hdr.Uid, hdr.Gid})
			return nil
		case tar.TypeSymlink:
			if exists {
				if fi.Mode()&fs.ModeSymlink != 0 {
					if link, err := os.Readlink(dst); err == nil && link == hdr.Linkname {
						return os.Lchown(dst, hdr.Uid, hdr.Gid)
					}
				}
				if !replace {
					return fmt.Errorf("%s differs from the bundle's", dst)
				}
				if err := os.Rename(dst, dst+".bak."+stamp); err != nil {
					return err
				}
			}
			if err := os.Symlink(hdr.Linkname, dst); err != nil {
				return err
			}
			return os.Lchown(dst, hdr.Uid, hdr.Gid)
		}

		// A regular file.
		tmp, err := os.CreateTemp(filepath.Dir(dst), ".serv-kun-import-*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		_, err = io.Copy(tmp, r)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		if exists {
			if same, err := sameFiles(dst, tmp.Name()); err != nil {
				return err
			} else if !same {
				if !replace {
					return fmt.Errorf("%s differs from the bundle's", dst)
				}
				if err := os.Rename(dst, dst+".bak."+stamp); err != nil {
					return err
				}
			}
		}
		if err := os.Chmod(tmp.Name(), fs.FileMode(hdr.Mode).Perm()); err != nil {
			return err
		}
		if err := os.Chown(tmp.Name(), hdr.Uid, hdr.Gid); err != nil {
			return err
		}
		return os.Rename(tmp.Name(), dst)
	})
	if err != nil {
		return err
	}
	// Directories last, deepest first: a 0500 directory set early would
	// refuse what goes into it.
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i].path) > len(dirs[j].path) })
	for _, d := range dirs {
		if err := os.Chmod(d.path, d.mode); err != nil {
			return err
		}
		if err := os.Chown(d.path, d.uid, d.gid); err != nil {
			return err
		}
	}
	return nil
}

// walkFiles calls fn for each entry of the files.tar at tarPath, its name
// checked to be a clean relative path under one of roots.
func walkFiles(tarPath string, roots []string, fn func(hdr *tar.Header, name string, r io.Reader) error) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("files in the bundle: %w", err)
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		if !underRoots(name, roots) {
			return fmt.Errorf("the bundle holds %q, outside the files its manifest names", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink:
		default:
			return fmt.Errorf("the bundle holds %q, which is not a file, directory or symlink", hdr.Name)
		}
		if err := fn(hdr, name, tr); err != nil {
			return err
		}
	}
}

// underRoots reports whether name is a clean relative path that is one of
// roots or inside one.
func underRoots(name string, roots []string) bool {
	if name == "" || path.IsAbs(name) || path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") {
		return false
	}
	for _, r := range roots {
		if name == r || strings.HasPrefix(name, r+"/") {
			return true
		}
	}
	return false
}

// noSymlinkBelow refuses a dst under dir reached through a symlink, which
// would put what is written somewhere else entirely.
func noSymlinkBelow(dir, dst string) error {
	rel, err := filepath.Rel(dir, filepath.Dir(dst))
	if err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	cur := dir
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink; not writing through it", cur)
		}
	}
	return nil
}

func sameContent(p string, r io.Reader) (bool, error) {
	f, err := os.Open(p)
	if err != nil {
		return false, err
	}
	defer f.Close()
	a, b := sha256.New(), sha256.New()
	if _, err := io.Copy(a, f); err != nil {
		return false, err
	}
	if _, err := io.Copy(b, r); err != nil {
		return false, err
	}
	return string(a.Sum(nil)) == string(b.Sum(nil)), nil
}

func sameFiles(a, b string) (bool, error) {
	f, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer f.Close()
	return sameContent(a, f)
}

// ── checks ──────────────────────────────────────────────────────────────

// RepoOf turns a git remote URL into owner/name, lowercased: the same for
// git@github.com:o/n.git, a deploy key's git@github-o_n:o/n.git alias and
// https://github.com/o/n. "" when it can't tell.
func RepoOf(url string) string {
	u := strings.TrimSpace(url)
	u = strings.TrimSuffix(strings.TrimSuffix(u, "/"), ".git")
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
		if j := strings.Index(u, "/"); j >= 0 {
			u = u[j+1:]
		} else {
			return ""
		}
	} else if i := strings.Index(u, ":"); i >= 0 {
		u = u[i+1:]
	} else {
		return ""
	}
	parts := strings.Split(strings.Trim(u, "/"), "/")
	if len(parts) < 2 || parts[len(parts)-2] == "" || parts[len(parts)-1] == "" {
		return ""
	}
	return strings.ToLower(parts[len(parts)-2] + "/" + parts[len(parts)-1])
}

// CountCopyRows counts the rows of each table in pg_restore's script output
// for a data-only restore: the lines between "COPY <table> ... FROM stdin;"
// and "\.", one per row — COPY's text format escapes the newlines inside
// values. Tables are named as pg_dump writes them, which is how format('%I.%I')
// does as well.
func CountCopyRows(r io.Reader) (map[string]int64, error) {
	counts := map[string]int64{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<30)
	table := ""
	for sc.Scan() {
		line := sc.Text()
		if table != "" {
			if line == `\.` {
				table = ""
				continue
			}
			counts[table]++
			continue
		}
		if strings.HasPrefix(line, "COPY ") && strings.HasSuffix(line, " FROM stdin;") {
			table = copyTable(line[len("COPY "):])
			if table == "" {
				return nil, fmt.Errorf("can't read the table name in %q", line)
			}
			counts[table] += 0
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if table != "" {
		return nil, fmt.Errorf("the data of %s ends early", table)
	}
	return counts, nil
}

// copyTable is the qualified table name at the start of s: up to the first
// space outside double quotes.
func copyTable(s string) string {
	quoted := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			quoted = !quoted
		case ' ':
			if !quoted {
				return s[:i]
			}
		}
	}
	return ""
}

// MajorOf is the major version in a server_version_num: 18 for 180001 (and
// 9 for 90624, which is all a comparison with 10 or later needs).
func MajorOf(versionNum int) int { return versionNum / 10000 }

// ParseVersionNum reads psql's output of SHOW server_version_num.
func ParseVersionNum(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("unexpected server_version_num %q", s)
	}
	return n, nil
}
