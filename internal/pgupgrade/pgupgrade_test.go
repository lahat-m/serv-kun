package pgupgrade

import (
	"reflect"
	"strings"
	"testing"
)

func TestRetag(t *testing.T) {
	cases := map[string]string{
		"postgres:18-alpine":               "postgres:19-alpine",
		"postgres:18":                      "postgres:19",
		"postgres:17.6-bookworm":           "postgres:19-bookworm",
		"docker.io/library/postgres:18.1":  "docker.io/library/postgres:19",
		"registry:5000/postgres:18-alpine": "registry:5000/postgres:19-alpine",
	}
	for in, want := range cases {
		got, err := Retag(in, "19")
		if err != nil || got != want {
			t.Errorf("Retag(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"postgres", "postgres:latest", "postgres:alpine", "postgres:18@sha256:abc", "registry:5000/postgres"} {
		if got, err := Retag(bad, "19"); err == nil {
			t.Errorf("Retag(%q) = %q, want an error", bad, got)
		}
	}
}

func TestIsPostgresImage(t *testing.T) {
	for _, ref := range []string{"postgres:18-alpine", "docker.io/library/postgres:18", "postgres", "myorg/postgres-ext:18"} {
		if !IsPostgresImage(ref) {
			t.Errorf("IsPostgresImage(%q) = false", ref)
		}
	}
	for _, ref := range []string{"nginx:stable-alpine", "ghcr.io/org/app:latest", "postgrest/postgrest:v12", "registry:5000/app"} {
		if IsPostgresImage(ref) {
			t.Errorf("IsPostgresImage(%q) = true", ref)
		}
	}
}

func TestRewriteImages(t *testing.T) {
	in := `services:
  postgres:
    image: postgres:18-alpine   # the database
  backup:
    image: "postgres:18-alpine"
  other:
    image: postgres:18-alpine3.22
  app:
    image: ${APP_IMAGE}
`
	got, n := RewriteImages(in, "postgres:18-alpine", "postgres:19-alpine")
	if n != 2 {
		t.Errorf("rewrote %d lines, want 2", n)
	}
	for _, want := range []string{
		"    image: postgres:19-alpine   # the database\n",
		`    image: "postgres:19-alpine"` + "\n",
		"    image: postgres:18-alpine3.22\n",
		"    image: ${APP_IMAGE}\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestParseCountsAndDiff(t *testing.T) {
	before, err := ParseCounts("public.users|3\npublic.posts|10\npublic.flyway_schema_history|7\n")
	if err != nil {
		t.Fatal(err)
	}
	same, _ := ParseCounts("public.posts|10\npublic.users|3\npublic.flyway_schema_history|7")
	if d := Diff(before, same); d != nil {
		t.Errorf("Diff of equal counts = %v", d)
	}
	after, _ := ParseCounts("public.users|3\npublic.posts|9\npublic.extra|1")
	want := []string{
		"public.extra: not there before, 1 rows after",
		"public.flyway_schema_history: 7 rows before, missing after",
		"public.posts: 10 rows before, 9 after",
	}
	if d := Diff(before, after); !reflect.DeepEqual(d, want) {
		t.Errorf("Diff = %v, want %v", d, want)
	}
	if _, err := ParseCounts("garbage"); err == nil {
		t.Error("want an error for a line without a separator")
	}
	if c, err := ParseCounts(""); err != nil || len(c) != 0 {
		t.Errorf("empty database: %v, %v", c, err)
	}
}

func TestLocate(t *testing.T) {
	mounts := []Mount{
		{Source: "mast-prod_pgdata", Target: "/var/lib/postgresql"},
		{Bind: true, Source: "/opt/x/init", Target: "/docker-entrypoint-initdb.d"},
	}
	m, rel, ok := Locate(mounts, "/var/lib/postgresql/19/docker")
	if !ok || m.Source != "mast-prod_pgdata" || rel != "19/docker" {
		t.Errorf("Locate = %+v %q %v", m, rel, ok)
	}
	if _, _, ok := Locate(mounts, "/var/lib/postgresqlx/data"); ok {
		t.Error("a sibling path with a shared prefix must not match")
	}

	legacy := []Mount{{Source: "pgdata", Target: "/var/lib/postgresql/data"}}
	m, rel, ok = Locate(legacy, "/var/lib/postgresql/data")
	if !ok || rel != "" {
		t.Errorf("Locate legacy = %+v %q %v", m, rel, ok)
	}
	// Same volume, both layouts: 17 kept its files at the volume's root, 19
	// would put its own in 19/docker — different places.
	if SameDir(m, rel, Mount{Source: "pgdata", Target: "/var/lib/postgresql"}, "19/docker") {
		t.Error("19/docker is not the volume root")
	}
	if !SameDir(m, "", Mount{Source: "pgdata", Target: "/elsewhere"}, "/") {
		t.Error("the root of the same volume is the same place wherever it is mounted")
	}
}

func TestRollbackOverride(t *testing.T) {
	got, err := RollbackOverride("postgres", "serv-kun-pgupgrade/mast-prod:pg18", []Mount{
		{Source: "mast-prod_pgdata", Target: "/var/lib/postgresql"},
		{Bind: true, Source: "/opt/mast/init", Target: "/docker-entrypoint-initdb.d"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `services:
  postgres:
    image: "serv-kun-pgupgrade/mast-prod:pg18"
    volumes: !override
      - type: volume
        source: serv_kun_pg_rollback_0
        target: "/var/lib/postgresql"
      - type: bind
        source: "/opt/mast/init"
        target: "/docker-entrypoint-initdb.d"
volumes:
  serv_kun_pg_rollback_0:
    external: true
    name: "mast-prod_pgdata"
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if _, err := RollbackOverride("postgres", "x", nil); err == nil {
		t.Error("want an error with no mounts")
	}
}

func TestParseClustersAndOlder(t *testing.T) {
	got := ParseClusters("/var/lib/postgresql/19/docker 19\n/var/lib/postgresql/18/docker 18\n\nbogus\n" +
		// An empty 18 cluster a first upgrade moved out of its way: never
		// a source, and listing it would make the real 18 ambiguous.
		AsideDir("/var/lib/postgresql/18/docker", "20261208-101500") + " 18\n")
	want := []Cluster{{"/var/lib/postgresql/18/docker", "18"}, {"/var/lib/postgresql/19/docker", "19"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseClusters = %v", got)
	}
	if !Older("9", "18") || Older("19", "18") || Older("18", "18") {
		t.Error("Older must compare numerically")
	}
}

func TestCleanupFor(t *testing.T) {
	vol := func(target string) Mount { return Mount{Source: "app_pgdata", Target: target} }
	cases := []struct {
		name   string
		src    Mount
		srcRel string
		dst    Mount
		dstRel string
		want   Cleanup
	}{
		{"18 to 19 on one volume", vol("/var/lib/postgresql"), "18/docker", vol("/var/lib/postgresql"), "19/docker", CleanupDir},
		// The bug this guards: 17 at the volume root (mounted at .../data),
		// 19 in 19/docker of the same volume mounted at /var/lib/postgresql.
		// Different targets, same volume — removing it deletes the new data.
		{"legacy root, same volume remounted", vol("/var/lib/postgresql/data"), "", vol("/var/lib/postgresql"), "19/docker", CleanupByHand},
		{"old cluster on a volume of its own", Mount{Source: "old"}, "", Mount{Source: "new"}, "19/docker", CleanupVolume},
		{"old cluster in a bind mount", Mount{Bind: true, Source: "/srv/pg"}, "", Mount{Source: "new"}, "19/docker", CleanupDir},
		{"new inside old directory", vol("/v"), "a", vol("/v"), "a/19/docker", CleanupByHand},
	}
	for _, c := range cases {
		if got := CleanupFor(c.src, c.srcRel, c.dst, c.dstRel); got != c.want {
			t.Errorf("%s: CleanupFor = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRenameDataVolume(t *testing.T) {
	in := `services:
  postgres:
    image: postgres:18-alpine
    volumes:
      - postgres-data:/var/lib/postgresql
  backup:
    image: postgres:18-alpine
    volumes:
      - postgres-backups:/backups

volumes:
  postgres-data:
    driver: local   # the database
  postgres-backups:
    driver: local

networks:
  internal:
`
	out, err := RenameDataVolume(in, "postgres-data", "pgdata")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer(
		"      - postgres-data:/var/lib/postgresql", "      - pgdata:/var/lib/postgresql",
		"  postgres-data:\n    driver: local   # the database", "  pgdata:\n    driver: local   # the database",
	).Replace(in)
	if out != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}

	// Each refusal leaves the file as it was.
	for name, c := range map[string]struct{ compose, from string }{
		"no mount line":      {strings.Replace(in, "postgres-data:/var/lib/postgresql", "./data:/var/lib/postgresql", 1), "postgres-data"},
		"pgdata declared":    {strings.Replace(in, "  postgres-backups:\n    driver", "  pgdata:\n  postgres-backups:\n    driver", 1), "postgres-data"},
		"not declared":       {strings.Replace(in, "  postgres-data:\n    driver: local   # the database\n", "", 1), "postgres-data"},
		"mounted twice":      {strings.Replace(in, "postgres-backups:/backups", "postgres-data:/var/lib/postgresql", 1), "postgres-data"},
		"no volumes section": {in[:strings.Index(in, "volumes:\n  postgres-data")], "postgres-data"},
	} {
		got, err := RenameDataVolume(c.compose, c.from, "pgdata")
		if err == nil || got != c.compose {
			t.Errorf("%s: err = %v, file changed: %v", name, err, got != c.compose)
		}
	}
}
