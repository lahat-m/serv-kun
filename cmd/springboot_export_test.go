package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lahat-m/serv-kun/internal/compose"
)

func parseStackConfig(t *testing.T, js string) stackConfig {
	t.Helper()
	var cfg stackConfig
	if err := json.Unmarshal([]byte(js), &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestStackDataVolumesLeavesTheDatabasesOut(t *testing.T) {
	cfg := parseStackConfig(t, `{"name":"kuniel","services":{
	  "postgres":{"image":"postgres:18-alpine","volumes":[{"type":"volume","source":"postgres-data","target":"/var/lib/postgresql"}]},
	  "backup":{"image":"postgres:18-alpine","volumes":[{"type":"volume","source":"postgres-backups","target":"/backups"},
	                                                   {"type":"bind","source":"/opt/kuniel/scripts/backup-postgres.sh","target":"/scripts/backup-postgres.sh"}]},
	  "nginx":{"image":"nginx:stable-alpine","volumes":[{"type":"volume","source":"certbot-www","target":"/var/www/certbot"},
	                                                   {"type":"volume","source":"certbot-certs","target":"/etc/letsencrypt"}]},
	  "certbot":{"image":"certbot/certbot","volumes":[{"type":"volume","source":"certbot-certs","target":"/etc/letsencrypt"}]},
	  "app":{"image":"ghcr.io/x/kuniel","volumes":[{"type":"volume","source":"uploads","target":"/data"}]}},
	 "volumes":{"postgres-data":{"name":"kuniel_postgres-data"},"postgres-backups":{"name":"kuniel_postgres-backups"},
	  "certbot-www":{"name":"kuniel_certbot-www"},"certbot-certs":{"name":"kuniel_certbot-certs"},
	  "uploads":{"name":"kuniel_uploads"},"shared":{"name":"shared","external":true},"unused":{"name":"kuniel_unused"}}}`)
	got := strings.Join(stackDataVolumes(cfg), ",")
	if got != "certbot-certs,certbot-www,uploads" {
		t.Errorf("stackDataVolumes = %s", got)
	}
}

func TestStackLocalFilesTakesWhatGitDoesNotTrack(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"certs/private.pem", "nginx/templates/app.conf.template", ".env.prod"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := parseStackConfig(t, `{"name":"kuniel","services":{
	  "app":{"volumes":[{"type":"bind","source":"`+dir+`/certs","target":"/etc/kuniel/certs"},
	                    {"type":"bind","source":"`+dir+`/certs/private.pem","target":"/k.pem"}]},
	  "nginx":{"volumes":[{"type":"bind","source":"/etc/serv-kun/edge/stack-realip.conf","target":"/etc/nginx/conf.d/r.conf"},
	                      {"type":"bind","source":"`+dir+`/missing","target":"/m"}]}}}`)
	// Not a git checkout: nothing is tracked, so certs/ goes along; what is
	// outside the directory, or missing, doesn't.
	got := strings.Join(stackLocalFiles(compose.Project{Dir: dir, EnvFile: ".env.prod"}, cfg), ",")
	if got != ".env.prod,certs" {
		t.Errorf("stackLocalFiles = %s", got)
	}
}

func TestTableRowsQueryCountsOrdinaryTablesOnly(t *testing.T) {
	if !strings.Contains(tableRowsQuery, "c.relkind = 'r'") {
		t.Errorf("CountQuery changed, and tableRowsQuery no longer narrows it:\n%s", tableRowsQuery)
	}
}
