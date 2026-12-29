// Package pgupgrade holds the parts of a Postgres major-version upgrade that
// don't need docker: working out image references, rewriting the compose
// file, comparing what was dumped with what was restored, and writing the
// compose override that puts the old version back.
//
// The upgrade itself is a dump and restore. pg_upgrade would be faster, but it
// needs both versions' binaries in one container, which the official images
// don't provide; a dump is version-independent and is also the backup.
package pgupgrade

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var leadingVersion = regexp.MustCompile(`^\d+(\.\d+)*`)

// Retag returns ref with the major version at the start of its tag replaced
// by major: postgres:18-alpine → postgres:19-alpine, postgres:17.6 →
// postgres:19. A minor version is dropped rather than carried over, since
// 18.3 says nothing about which 19.x exists. A digest-pinned or tagless
// reference, or a tag that doesn't start with a version ("latest", "alpine"),
// can't be retagged and is an error: guessing would pull some other image.
func Retag(ref, major string) (string, error) {
	if strings.Contains(ref, "@") {
		return "", fmt.Errorf("%s is pinned to a digest, so the version to move to can't be worked out from it", ref)
	}
	i := strings.LastIndex(ref, ":")
	if i <= strings.LastIndex(ref, "/") {
		return "", fmt.Errorf("%s has no tag, so it names no version (it means :latest)", ref)
	}
	tag := ref[i+1:]
	v := leadingVersion.FindString(tag)
	if v == "" {
		return "", fmt.Errorf("the tag of %s doesn't start with a version", ref)
	}
	return ref[:i+1] + major + tag[len(v):], nil
}

// IsPostgresImage reports whether ref names the official postgres image or a
// derivative named after it (postgres, library/postgres, myorg/postgres-ext).
func IsPostgresImage(ref string) bool {
	name, _, _ := strings.Cut(ref, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	base := path.Base(name)
	return base == "postgres" || strings.HasPrefix(base, "postgres-")
}

// imageLine matches a compose "image:" line, capturing the indentation, the
// key, an optional opening quote, the reference, a closing quote and the rest.
var imageLine = regexp.MustCompile(`(?m)^([ \t]*image:[ \t]*)(["']?)([^"'\s#]+)(["']?)([ \t]*(?:#.*)?)$`)

// RewriteImages replaces every "image: from" line of a compose file with
// "image: to", leaving quoting, indentation and comments alone, and reports
// how many it changed. Only whole references are replaced, so changing
// postgres:18-alpine leaves postgres:18-alpine3.22 untouched.
func RewriteImages(compose, from, to string) (string, int) {
	n := 0
	out := imageLine.ReplaceAllStringFunc(compose, func(line string) string {
		m := imageLine.FindStringSubmatch(line)
		if m[3] != from {
			return line
		}
		n++
		return m[1] + m[2] + to + m[4] + m[5]
	})
	return out, n
}

// Counts maps "schema.table" to its exact row count.
type Counts map[string]int64

// ParseCounts reads psql -At -F'|' output of CountQuery.
func ParseCounts(out string) (Counts, error) {
	c := Counts{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		table, n, ok := strings.Cut(line, "|")
		if !ok {
			return nil, fmt.Errorf("unexpected row count line %q", line)
		}
		v, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("unexpected row count in %q", line)
		}
		c[table] = v
	}
	return c, nil
}

// CountQuery counts the rows of every ordinary table outside the system
// schemas, exactly — the statistics estimates in pg_class are no use for
// telling whether a restore lost rows.
const CountQuery = `SELECT format('%I.%I', n.nspname, c.relname),
       (xpath('/row/c/text()', query_to_xml(format('SELECT count(*) AS c FROM %I.%I', n.nspname, c.relname), false, true, '')))[1]::text
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%'
 ORDER BY 1`

// Diff lists how after differs from before, one line per table, sorted; nil
// when they match.
func Diff(before, after Counts) []string {
	var out []string
	for t, n := range before {
		m, ok := after[t]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("%s: %d rows before, missing after", t, n))
		case m != n:
			out = append(out, fmt.Sprintf("%s: %d rows before, %d after", t, n, m))
		}
	}
	for t, m := range after {
		if _, ok := before[t]; !ok {
			out = append(out, fmt.Sprintf("%s: not there before, %d rows after", t, m))
		}
	}
	sort.Strings(out)
	return out
}

// Mount is a container mount as `docker run -v` takes it: a volume name or
// an absolute host path, and where it goes.
type Mount struct {
	Bind   bool
	Source string
	Target string
}

// Arg renders m for `docker run -v`.
func (m Mount) Arg() string { return m.Source + ":" + m.Target }

// Locate finds the mount that holds dir inside the container and returns it
// with dir's path relative to the mount's root. ok is false when no mount
// covers dir, which means the data would land in the container's own layer.
func Locate(mounts []Mount, dir string) (Mount, string, bool) {
	var best Mount
	found := false
	for _, m := range mounts {
		t := strings.TrimSuffix(m.Target, "/")
		if dir != t && !strings.HasPrefix(dir, t+"/") {
			continue
		}
		if !found || len(t) > len(strings.TrimSuffix(best.Target, "/")) {
			best, found = m, true
		}
	}
	if !found {
		return Mount{}, "", false
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(dir, strings.TrimSuffix(best.Target, "/")), "/")
	return best, rel, true
}

// SameVolume reports whether two mounts are the same volume or host
// directory, wherever each is mounted.
func SameVolume(a, b Mount) bool { return a.Bind == b.Bind && a.Source == b.Source }

// Cleanup says how the old cluster's files can be removed once the new one is
// trusted, without touching the new one.
type Cleanup int

const (
	// CleanupDir: delete the old data directory.
	CleanupDir Cleanup = iota
	// CleanupVolume: the old cluster fills a volume of its own; remove it.
	CleanupVolume
	// CleanupByHand: the new cluster is inside the old one's directory, so
	// any one-line delete takes the new data with it.
	CleanupByHand
)

// CleanupFor decides how to remove the old cluster (src, at srcRel in its
// mount) given where the new one is (dst, at dstRel).
func CleanupFor(src Mount, srcRel string, dst Mount, dstRel string) Cleanup {
	srcRel, dstRel = path.Clean("/"+srcRel), path.Clean("/"+dstRel)
	if SameVolume(src, dst) {
		if srcRel == "/" || strings.HasPrefix(dstRel, srcRel+"/") {
			return CleanupByHand
		}
		return CleanupDir
	}
	if srcRel == "/" && !src.Bind {
		return CleanupVolume
	}
	return CleanupDir
}

// SameDir reports whether two data directories, each given as the mount that
// holds it and the path inside that mount, are the same place on disk.
func SameDir(a Mount, aRel string, b Mount, bRel string) bool {
	return SameVolume(a, b) && path.Clean("/"+aRel) == path.Clean("/"+bRel)
}

// RollbackOverride renders a compose override that runs service on image with
// exactly mounts — the container as it was before the upgrade. !override
// replaces the service's volume list outright instead of merging into it,
// which matters when the upgrade moved the data to another volume or path.
func RollbackOverride(service, image string, mounts []Mount) (string, error) {
	if len(mounts) == 0 {
		return "", errors.New("no mounts to put back")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "services:\n  %s:\n    image: %q\n    volumes: !override\n", service, image)
	var volumes []string
	for i, m := range mounts {
		if m.Bind {
			fmt.Fprintf(&b, "      - type: bind\n        source: %q\n        target: %q\n", m.Source, m.Target)
			continue
		}
		key := fmt.Sprintf("serv_kun_pg_rollback_%d", i)
		fmt.Fprintf(&b, "      - type: volume\n        source: %s\n        target: %q\n", key, m.Target)
		volumes = append(volumes, fmt.Sprintf("  %s:\n    external: true\n    name: %q\n", key, m.Source))
	}
	if len(volumes) > 0 {
		b.WriteString("volumes:\n")
		for _, v := range volumes {
			b.WriteString(v)
		}
	}
	return b.String(), nil
}

// Cluster is a data directory found on a volume: where it is, inside the
// container that mounts the volume, and the major version that wrote it.
type Cluster struct {
	Dir   string
	Major string
}

// asideMarker is in the name of every directory an upgrade moved aside.
const asideMarker = ".serv-kun-"

// AsideDir is where an upgrade moves a cluster that was in its way.
func AsideDir(pgdata, stamp string) string {
	return pgdata + asideMarker + stamp
}

// ParseClusters reads "<dir> <PG_VERSION contents>" lines. Clusters an
// earlier upgrade moved aside are left out: none is ever the data to
// migrate, and one of an older version would make the real one ambiguous.
func ParseClusters(out string) []Cluster {
	var cs []Cluster
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		dir, major, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || dir == "" || major == "" || strings.Contains(path.Base(dir), asideMarker) {
			continue
		}
		cs = append(cs, Cluster{Dir: dir, Major: strings.TrimSpace(major)})
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].Dir < cs[j].Dir })
	return cs
}

// Older reports whether major a is lower than b, numerically.
func Older(a, b string) bool {
	x, errA := strconv.Atoi(a)
	y, errB := strconv.Atoi(b)
	if errA != nil || errB != nil {
		return a < b
	}
	return x < y
}

// RenameDataVolume points compose's database at the volume key to instead of
// from: the short-syntax line mounting from at the Postgres data directory,
// and from's key under the top-level volumes:, which keeps what is set under
// it. Each has to be there once, and to not at all, or compose comes back
// unchanged with an error saying which.
func RenameDataVolume(compose, from, to string) (string, error) {
	mount := regexp.MustCompile(`(?m)^([ \t]*-[ \t]*["']?)` + regexp.QuoteMeta(from) +
		`(:/var/lib/postgresql(?:/data)?/?(?::[a-z,]+)?["']?[ \t]*(?:#.*)?)$`)
	if n := len(mount.FindAllStringIndex(compose, -1)); n != 1 {
		return compose, fmt.Errorf("found %d lines mounting %s at the database's directory, not one", n, from)
	}

	lines := strings.Split(compose, "\n")
	section := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "volumes:") && strings.TrimSpace(strings.SplitN(strings.TrimPrefix(l, "volumes:"), "#", 2)[0]) == "" {
			section = i
		}
	}
	if section < 0 {
		return compose, fmt.Errorf("no top-level volumes: declares %s", from)
	}
	indent, at := "", -1
	for i := section + 1; i < len(lines); i++ {
		l := lines[i]
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if l[0] != ' ' && l[0] != '\t' {
			break // the next top-level key
		}
		ind := l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		if indent == "" {
			indent = ind
		}
		if ind != indent {
			continue // a volume's own settings
		}
		key := strings.Trim(strings.SplitN(t, ":", 2)[0], `"'`)
		switch key {
		case to:
			return compose, fmt.Errorf("the top-level volumes: declares %s already", to)
		case from:
			if at >= 0 {
				return compose, fmt.Errorf("the top-level volumes: declares %s twice", from)
			}
			at = i
		}
	}
	if at < 0 {
		return compose, fmt.Errorf("the top-level volumes: doesn't declare %s", from)
	}
	t := strings.TrimLeft(lines[at], " \t")
	lines[at] = indent + to + t[strings.Index(t, ":"):]

	out := strings.Join(lines, "\n")
	return mount.ReplaceAllString(out, "${1}"+to+"${2}"), nil
}
