// Package standard is what serv-kun sets a stack up with, and what it holds
// the stacks already running up against: one place to change when a newer
// version becomes the standard.
package standard

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// PostgresMajor is the PostgreSQL major version new stacks run.
	PostgresMajor = 19
	// PostgresImage is the image the database and its backup loop run. The
	// major only: the tag keeps receiving each minor release.
	PostgresImage = "postgres:19-alpine"

	// NginxVersion is the nginx branch the stacks' nginx and the front proxy
	// run: the newest one. A branch's tag is rebuilt with fixes until the
	// next one replaces it — the nightly update says when that has happened,
	// and the next serv-kun names the newer branch here.
	NginxVersion = "1.31"
	// NginxImage is NginxVersion's alpine image.
	NginxImage = "nginx:" + NginxVersion + "-alpine"

	// DataVolume is the compose volume key Postgres keeps its data on, so
	// the volume is <project>_pgdata.
	DataVolume = "pgdata"
)

// NginxFor is the standard nginx image in image's flavour: alpine for an
// alpine tag, the Debian one otherwise.
func NginxFor(image string) string {
	if _, tag := splitImage(image); tag == "" || strings.Contains(tag, "alpine") {
		return NginxImage
	}
	return "nginx:" + NginxVersion
}

// NginxBehind reports whether image is an nginx image that isn't on the
// standard branch or a newer one: an older branch, or a tag that names no
// branch at all (stable, mainline, latest), which moves on its own.
func NginxBehind(image string) bool {
	name, tag := splitImage(image)
	if name != "nginx" {
		return false
	}
	v, ok := minorVersion(tag)
	if !ok {
		return true
	}
	want, _ := minorVersion(NginxVersion)
	return v[0] < want[0] || (v[0] == want[0] && v[1] < want[1])
}

// IsNginx reports whether image is the official nginx image.
func IsNginx(image string) bool {
	name, _ := splitImage(image)
	return name == "nginx"
}

// PostgresBehind reports whether major, a PostgreSQL major version such as
// "18", is older than the standard. "" (unknown) is not.
func PostgresBehind(major string) bool {
	n, err := strconv.Atoi(major)
	return err == nil && n < PostgresMajor
}

// PostgresUpgrade is the command that moves a stack's database to the
// standard: the version and, with it, the data volume.
func PostgresUpgrade() string {
	return fmt.Sprintf("sudo serv-kun springboot postgres-upgrade --to %d", PostgresMajor)
}

// splitImage is an image reference's repository, without docker.io/library/,
// and its tag ("" for none). A digest is dropped.
func splitImage(image string) (string, string) {
	name, _, _ := strings.Cut(image, "@")
	tag := ""
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name, tag = name[:i], name[i+1:]
	}
	return strings.TrimPrefix(strings.TrimPrefix(name, "docker.io/"), "library/"), tag
}

// minorVersion reads the major.minor a tag starts with: 1.31 from
// 1.31-alpine or 1.31.11-alpine3.22.
func minorVersion(tag string) ([2]int, bool) {
	var v [2]int
	head, _, _ := strings.Cut(tag, "-")
	parts := strings.Split(head, ".")
	if len(parts) < 2 {
		return v, false
	}
	for i := 0; i < 2; i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}
