// Package pgguard decides whether recreating a Postgres container would
// quietly start it on an empty database.
//
// A new major version can't read the old data files. The official image
// from 18 on keeps them in a per-version directory — /var/lib/postgresql/18/
// docker — and a 19 container that finds 18's there refuses to initialise, so
// the database crash-loops and the site goes down with it. Older layouts and
// a renamed volume are worse because they don't look like a failure: a fresh
// cluster starts, the app creates its tables again, and the data sits
// untouched somewhere nothing reads it. The fix is a dump and restore done on
// purpose (springboot postgres-upgrade), never a container recreated at 03:30
// by a timer.
package pgguard

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// DataRoot is where the official image keeps its data, in every layout it
// has used (/var/lib/postgresql/data before 18, /var/lib/postgresql/<major>/
// docker from 18).
const DataRoot = "/var/lib/postgresql"

// State is a Postgres service as it runs now, or as the compose file would
// start it.
type State struct {
	// RunsServer is whether the container runs the postgres server, rather
	// than some other command on the postgres image (a pg_dump loop).
	RunsServer bool
	// Major is the PostgreSQL major version, "" if unknown.
	Major string
	// Mounts maps each mount target to what is mounted there: a volume's
	// name, or "bind:<path>" for a bind mount.
	Mounts map[string]string
}

// HoldsData reports whether s keeps database files on a mount — the
// database itself, as opposed to a service that only runs pg_dump against it.
//
// A data mount alone doesn't settle it: the image declares DataRoot as a
// VOLUME, so every container made from it — a backup loop included — gets an
// anonymous volume there, empty and unused. Only one that runs the server
// keeps a database in it.
func (s State) HoldsData() bool {
	if !s.RunsServer {
		return false
	}
	for target := range s.Mounts {
		if isDataTarget(target) {
			return true
		}
	}
	return false
}

func isDataTarget(target string) bool {
	return target == DataRoot || strings.HasPrefix(target, DataRoot+"/")
}

var anonymousVolume = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Problems lists why replacing running with planned would leave the
// database's data behind, or nil when it is safe.
func Problems(running, planned State) []string {
	if !running.HoldsData() {
		return nil
	}

	var problems []string
	if running.Major != "" && planned.Major != "" && running.Major != planned.Major {
		problems = append(problems, fmt.Sprintf(
			"it runs PostgreSQL %s and the compose file asks for %s. A new major version can't read "+
				"the old data files: it would start an empty database beside them",
			running.Major, planned.Major))
	}

	targets := make([]string, 0, len(running.Mounts))
	for t := range running.Mounts {
		if isDataTarget(t) {
			targets = append(targets, t)
		}
	}
	sort.Strings(targets)
	for _, target := range targets {
		now := running.Mounts[target]
		next, ok := planned.Mounts[target]
		switch {
		case ok && next != now:
			problems = append(problems, fmt.Sprintf(
				"its data is on %s, and the compose file would mount %s at %s instead — "+
					"an empty database, with the data left on %s",
				describe(now), describe(next), target, describe(now)))
		case !ok && !anonymousVolume.MatchString(now):
			// An anonymous volume is carried over when compose recreates a
			// container; a named one that the file no longer mentions isn't.
			problems = append(problems, fmt.Sprintf(
				"its data is on %s at %s, and the compose file no longer mounts anything there — "+
					"it would start on an empty anonymous volume",
				describe(now), target))
		}
	}
	return problems
}

func describe(mount string) string {
	if path, ok := strings.CutPrefix(mount, "bind:"); ok {
		return "the directory " + path
	}
	if anonymousVolume.MatchString(mount) {
		return "an anonymous volume (" + mount[:12] + ")"
	}
	return "volume " + mount
}

// MajorFromEnv reads PG_MAJOR, which the official image sets.
func MajorFromEnv(env []string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PG_MAJOR="); ok {
			return v
		}
	}
	return ""
}

var leadingDigits = regexp.MustCompile(`^\d+`)

// MajorFromTag reads the major version out of an image tag — "19-alpine",
// "18.7", "17" — for an image that hasn't been pulled yet. "latest" and
// tagless references give "", which disables the version check rather than
// guess.
func MajorFromTag(image string) string {
	name, _, _ := strings.Cut(image, "@")
	i := strings.LastIndex(name, ":")
	if i <= strings.LastIndex(name, "/") {
		return ""
	}
	return leadingDigits.FindString(name[i+1:])
}

// RunsServer reports whether a container with this entrypoint and command
// runs the postgres server. The image's default is entrypoint
// docker-entrypoint.sh with command "postgres"; a service that overrides
// either to run something else is a client of the database, not the database.
func RunsServer(entrypoint, cmd []string) bool {
	isPostgres := func(args []string) bool {
		return len(args) > 0 && (args[0] == "postgres" || strings.HasSuffix(args[0], "/postgres"))
	}
	if isPostgres(entrypoint) {
		return true
	}
	if len(entrypoint) > 0 && !strings.HasSuffix(entrypoint[0], "docker-entrypoint.sh") {
		return false
	}
	// The image's entrypoint runs the server for a command that starts with a
	// flag, too ("if first arg looks like a flag, assume we want to run
	// postgres server"), and `command: -c shared_buffers=1GB` is the usual
	// way to tune it in compose.
	return isPostgres(cmd) || (len(cmd) > 0 && strings.HasPrefix(cmd[0], "-"))
}
