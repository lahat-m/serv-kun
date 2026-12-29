package cmd

import (
	"strings"
	"testing"
)

const kunielLikeConfig = `{"name":"kuniel","services":{
  "postgres":{"image":"postgres:18-alpine","volumes":[{"type":"volume","source":"postgres-data","target":"/var/lib/postgresql"}]},
  "backup":{"image":"postgres:18-alpine","entrypoint":["/bin/sh","/scripts/backup-postgres.sh"],
            "volumes":[{"type":"volume","source":"postgres-backups","target":"/backups"}]},
  "nginx":{"image":"nginx:1.27-alpine"},
  "app":{"image":"ghcr.io/x/kuniel:latest"}},
 "volumes":{"postgres-data":{"name":"kuniel_postgres-data"},"postgres-backups":{"name":"kuniel_postgres-backups"}}}`

func TestStandardNotesForAnOldStack(t *testing.T) {
	notes := standardNotes(parseStackConfig(t, kunielLikeConfig))
	if len(notes) != 2 {
		t.Fatalf("notes = %q", notes)
	}
	if !strings.Contains(notes[0], "PostgreSQL 18 on the volume postgres-data") || !strings.Contains(notes[0], "postgres-upgrade --to 19") {
		t.Errorf("database note = %q", notes[0])
	}
	if !strings.Contains(notes[1], "nginx runs nginx:1.27-alpine; the standard is nginx:1.31-alpine") {
		t.Errorf("nginx note = %q", notes[1])
	}
}

func TestStandardNotesForAStandardStack(t *testing.T) {
	cfg := parseStackConfig(t, strings.NewReplacer("postgres:18-alpine", "postgres:19-alpine",
		"nginx:1.27-alpine", "nginx:1.31-alpine", "postgres-data", "pgdata").Replace(kunielLikeConfig))
	if notes := standardNotes(cfg); len(notes) != 0 {
		t.Errorf("notes for a stack on the standard = %q", notes)
	}
}

func TestVolumeRenameBlocked(t *testing.T) {
	if why := volumeRenameBlocked(parseStackConfig(t, kunielLikeConfig), "postgres", "postgres-data"); why != "" {
		t.Errorf("kuniel's volume can't move: %s", why)
	}
	for name, js := range map[string]string{
		"named":         strings.Replace(kunielLikeConfig, `"name":"kuniel_postgres-data"`, `"name":"shared-db"`, 1),
		"pgdata exists": strings.Replace(kunielLikeConfig, `"volumes":{`, `"volumes":{"pgdata":{"name":"kuniel_pgdata"},`, 1),
		"mounted twice": strings.Replace(kunielLikeConfig, `"source":"postgres-backups"`, `"source":"postgres-data"`, 1),
	} {
		if why := volumeRenameBlocked(parseStackConfig(t, js), "postgres", "postgres-data"); why == "" {
			t.Errorf("%s: the rename isn't blocked", name)
		}
	}
}
