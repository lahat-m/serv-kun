package pgguard

import (
	"strings"
	"testing"
)

const anon = "3f9c1e0b5a7d2c4e6f8a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e"

func db(major string, mounts map[string]string) State {
	return State{RunsServer: true, Major: major, Mounts: mounts}
}

// The incident this exists for: the compose file moved to postgres:19 and a
// renamed volume in one edit, and `up -d` brought the stack up healthy on an
// empty database.
func TestMajorBumpAndRenamedVolumeAreBothReported(t *testing.T) {
	running := db("18", map[string]string{"/var/lib/postgresql": "mast-prod_postgres-data"})
	planned := db("19", map[string]string{"/var/lib/postgresql": "mast-prod_pgdata"})

	p := Problems(running, planned)
	if len(p) != 2 {
		t.Fatalf("want 2 problems, got %d: %q", len(p), p)
	}
	if !strings.Contains(p[0], "PostgreSQL 18") || !strings.Contains(p[0], "19") {
		t.Errorf("major-version problem doesn't name both versions: %s", p[0])
	}
	if !strings.Contains(p[1], "mast-prod_postgres-data") || !strings.Contains(p[1], "mast-prod_pgdata") {
		t.Errorf("volume problem doesn't name both volumes: %s", p[1])
	}
}

func TestMajorBumpAloneIsReported(t *testing.T) {
	mounts := map[string]string{"/var/lib/postgresql": "p_pgdata"}
	if p := Problems(db("18", mounts), db("19", mounts)); len(p) != 1 {
		t.Errorf("want 1 problem, got %q", p)
	}
}

// A patch release on the same volume is exactly what the nightly update is for.
func TestPatchUpdateOnTheSameVolumeIsSafe(t *testing.T) {
	mounts := map[string]string{"/var/lib/postgresql": "p_pgdata", "/backups": "p_backups"}
	if p := Problems(db("19", mounts), db("19", mounts)); p != nil {
		t.Errorf("same major, same volume: want no problems, got %q", p)
	}
}

// The backup service runs the postgres image but holds no database; moving
// it to a newer pg_dump is fine (newer pg_dump reads older servers).
func TestServiceWithoutADataMountIsNotGuarded(t *testing.T) {
	running := db("18", map[string]string{"/backups": "p_backups", "/scripts": "bind:/opt/app/scripts"})
	planned := db("19", map[string]string{"/backups": "p_backups", "/scripts": "bind:/opt/app/scripts"})
	if p := Problems(running, planned); p != nil {
		t.Errorf("backup service: want no problems, got %q", p)
	}
}

func TestPre18DataLayoutIsGuardedToo(t *testing.T) {
	running := db("16", map[string]string{"/var/lib/postgresql/data": "p_pgdata"})
	planned := db("16", map[string]string{"/var/lib/postgresql/data": "bind:/srv/pg"})
	if p := Problems(running, planned); len(p) != 1 || !strings.Contains(p[0], "/srv/pg") {
		t.Errorf("want the bind-mount switch reported, got %q", p)
	}
}

func TestDroppedNamedVolumeIsReported(t *testing.T) {
	running := db("19", map[string]string{"/var/lib/postgresql": "p_pgdata"})
	planned := db("19", map[string]string{})
	if p := Problems(running, planned); len(p) != 1 || !strings.Contains(p[0], "no longer mounts") {
		t.Errorf("want the dropped mount reported, got %q", p)
	}
}

// compose carries an anonymous volume over to the recreated container, so a
// file that never named one isn't dropping anything.
func TestAnonymousVolumeIsCarriedOver(t *testing.T) {
	running := db("19", map[string]string{"/var/lib/postgresql": anon})
	if p := Problems(running, db("19", map[string]string{})); p != nil {
		t.Errorf("anonymous volume: want no problems, got %q", p)
	}
	// …but a major bump on it still orphans the data.
	if p := Problems(running, db("20", map[string]string{})); len(p) != 1 {
		t.Errorf("major bump on an anonymous volume: want 1 problem, got %q", p)
	}
}

// Without a version on either side, only the volume can be judged.
func TestUnknownMajorDisablesOnlyTheVersionCheck(t *testing.T) {
	mounts := map[string]string{"/var/lib/postgresql": "p_pgdata"}
	if p := Problems(db("18", mounts), db("", mounts)); p != nil {
		t.Errorf("want no problems with an unknown planned major, got %q", p)
	}
}

func TestMajorFromEnv(t *testing.T) {
	env := []string{"PATH=/usr/bin", "PG_MAJOR=19", "PGDATA=/var/lib/postgresql/19/docker"}
	if got := MajorFromEnv(env); got != "19" {
		t.Errorf("MajorFromEnv = %q", got)
	}
	if got := MajorFromEnv([]string{"PATH=/usr/bin"}); got != "" {
		t.Errorf("MajorFromEnv without PG_MAJOR = %q", got)
	}
}

func TestMajorFromTag(t *testing.T) {
	cases := map[string]string{
		"postgres:19-alpine":                     "19",
		"postgres:18.7":                          "18",
		"docker.io/library/postgres:17":          "17",
		"localhost:5000/postgres:16-bookworm":    "16",
		"postgres:latest":                        "",
		"postgres":                               "",
		"localhost:5000/postgres":                "",
		"postgres:19-alpine@sha256:" + anon[:64]: "19",
	}
	for image, want := range cases {
		if got := MajorFromTag(image); got != want {
			t.Errorf("MajorFromTag(%q) = %q, want %q", image, got, want)
		}
	}
}

// The backup service runs the postgres image with its own command. The
// image's VOLUME still gives it an anonymous volume at the data root, so the
// mount alone can't tell it from the database — what it runs does.
func TestBackupLoopOnThePostgresImageIsNotGuarded(t *testing.T) {
	backup := State{RunsServer: false, Major: "18", Mounts: map[string]string{"/var/lib/postgresql": anon, "/backups": "p_backups"}}
	if p := Problems(backup, State{Major: "19"}); p != nil {
		t.Errorf("backup loop: want no problems, got %q", p)
	}
}

func TestRunsServer(t *testing.T) {
	cases := []struct {
		entrypoint, cmd []string
		want            bool
	}{
		{[]string{"docker-entrypoint.sh"}, []string{"postgres"}, true}, // the image default
		{[]string{"docker-entrypoint.sh"}, []string{"postgres", "-c", "max_connections=200"}, true},
		{[]string{"/usr/local/bin/docker-entrypoint.sh"}, []string{"postgres"}, true},
		{nil, []string{"postgres"}, true},
		{[]string{"postgres"}, nil, true},
		{[]string{"/bin/sh", "/scripts/backup-postgres.sh"}, nil, false}, // the scaffold's backup service
		{[]string{"docker-entrypoint.sh"}, []string{"sleep", "3600"}, false},
		// compose `command: -c shared_buffers=1GB`: the entrypoint puts
		// postgres in front of a command that starts with a flag.
		{[]string{"docker-entrypoint.sh"}, []string{"-c", "shared_buffers=1GB"}, true},
		{[]string{"docker-entrypoint.sh"}, []string{"--max_connections=200"}, true},
		{[]string{"/bin/sh", "-c"}, []string{"postgres"}, false},
	}
	for _, c := range cases {
		if got := RunsServer(c.entrypoint, c.cmd); got != c.want {
			t.Errorf("RunsServer(%q, %q) = %v, want %v", c.entrypoint, c.cmd, got, c.want)
		}
	}
}
