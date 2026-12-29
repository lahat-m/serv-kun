package scaffold

import (
	"regexp"
	"strings"
	"testing"

	"github.com/lahat-m/serv-kun/internal/standard"
)

func testParams() Params {
	return Params{
		AppName:      "myapp",
		AppPort:      "8080",
		MaxBodySize:  "50M",
		IncludeCerts: true,
		ProjectName:  "myapp-prod",
	}
}

// The name has to be a top-level key — at column 0 — or compose treats it as
// part of whatever block precedes it and silently falls back to the directory
// name, which is the default this exists to escape.
func TestComposeDeclaresProjectNameAtTopLevel(t *testing.T) {
	files, err := Generate(testParams())
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	compose := files[0].Content

	if !strings.Contains(compose, "\nname: myapp-prod\n") {
		t.Errorf("compose file has no top-level name: key\n---\n%s", compose)
	}
	if strings.Index(compose, "\nname: myapp-prod\n") > strings.Index(compose, "\nservices:") {
		t.Errorf("name: must come before services:\n---\n%s", compose)
	}
}

// Every line here was a real deploy failure before it was a test. An unset
// secret becomes an empty string rather than an error, so the job hands
// ssh-action a blank host; without set -e a failed deploy runs on to the next
// command and the job can still exit 0; an unquoted empty app dir turns `cd`
// into "go to the login directory" and deploys from the wrong place; and the
// prune ran unprivileged against a socket the deploy user cannot open.
func TestDeployWorkflowFailsLoudlyRatherThanQuietly(t *testing.T) {
	for _, want := range []string{
		"Check the deploy secrets are present",
		"::error::Deploy secrets not set:",
		"set -e",
		`cd "${{ secrets.HETZNER_APP_DIR }}"`,
		"sudo serv-kun springboot deploy",
		"sudo docker image prune -f",
	} {
		if !strings.Contains(DeployWorkflow, want) {
			t.Errorf("deploy workflow is missing %q", want)
		}
	}

	// The guard is worth nothing after the step it guards.
	if strings.Index(DeployWorkflow, "Check the deploy secrets are present") >
		strings.Index(DeployWorkflow, "Deploy over SSH") {
		t.Error("the secrets check must come before the SSH step")
	}

	// `set -e` has to be the first line of the script, not merely present.
	script := DeployWorkflow[strings.Index(DeployWorkflow, "script: |"):]
	if first := strings.TrimSpace(strings.Split(script, "\n")[1]); first != "set -e" {
		t.Errorf("first line of the deploy script is %q, want \"set -e\"", first)
	}
}

func TestGenerateReturnsAllFiles(t *testing.T) {
	files, err := Generate(testParams())
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	want := []string{
		"docker-compose.prod.yml",
		"nginx/templates/app.conf.template",
		"nginx/conf.d/hardening.conf",
		"scripts/backup-postgres.sh",
		".github/workflows/deploy.yml",
		".github/workflows/ssh-access.yml",
		"DEPLOY.md",
	}
	if len(files) != len(want) {
		t.Fatalf("Generate() returned %d files, want %d", len(files), len(want))
	}
	for i, w := range want {
		if files[i].Path != w {
			t.Errorf("files[%d].Path = %q, want %q", i, files[i].Path, w)
		}
		if files[i].Content == "" {
			t.Errorf("files[%d] (%s) has empty content", i, files[i].Path)
		}
	}
}

func TestBackupScriptIsExecutable(t *testing.T) {
	files, err := Generate(testParams())
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	for _, f := range files {
		if f.Path == "scripts/backup-postgres.sh" && !f.Exec {
			t.Error("scripts/backup-postgres.sh should be marked Exec")
		}
	}
}

func TestComposeUsesAppNameAndPort(t *testing.T) {
	files, err := Generate(testParams())
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	compose := fileContent(t, files, "docker-compose.prod.yml")

	for _, want := range []string{
		// The nginx image only runs its /docker-entrypoint.d/ scripts — the
		// envsubst pass that renders templates/ into conf.d/ — when the command
		// starts with "nginx". The cert-reload loop overrides command with a
		// shell, so the entrypoint has to be invoked explicitly; without it
		// nginx serves only its default site and ACME challenges 404.
		"exec /docker-entrypoint.sh nginx -g 'daemon off;'",
		"container_name: myapp-app",
		"container_name: myapp-db",
		"container_name: myapp-nginx",
		"./certs:/etc/myapp/certs:ro",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose output missing %q\n---\n%s", want, compose)
		}
	}
}

func TestComposeOmitsCertsWhenDisabled(t *testing.T) {
	p := testParams()
	p.IncludeCerts = false
	files, err := Generate(p)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	compose := fileContent(t, files, "docker-compose.prod.yml")

	if strings.Contains(compose, "./certs:") {
		t.Errorf("compose output should not mount ./certs when IncludeCerts is false\n---\n%s", compose)
	}
}

func TestNginxConfUsesPortAndMaxBodySize(t *testing.T) {
	files, err := Generate(testParams())
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	conf := fileContent(t, files, "nginx/templates/app.conf.template")

	for _, want := range []string{
		"proxy_pass http://$upstream_app:8080;",
		"client_max_body_size 50M;",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("nginx conf missing %q\n---\n%s", want, conf)
		}
	}
}

func fileContent(t *testing.T, files []File, path string) string {
	t.Helper()
	for _, f := range files {
		if f.Path == path {
			return f.Content
		}
	}
	t.Fatalf("no file with path %q", path)
	return ""
}

// Every infrastructure image must use a tag that keeps receiving fixes. A
// pinned nginx minor (1.27-alpine) froze in April 2025 and shipped unpatched
// in every generated stack after that; the nightly update can only pull what
// the tag points at.
func TestComposeInfraImagesUseMaintainedTags(t *testing.T) {
	files, err := Generate(testParams())
	if err != nil {
		t.Fatal(err)
	}
	compose := fileContent(t, files, "docker-compose.prod.yml")

	// The standard nginx branch — the newest, whose tag is rebuilt with fixes.
	if !strings.Contains(compose, "    image: "+standard.NginxImage+"\n") {
		t.Errorf("compose doesn't run %s\n---\n%s", standard.NginxImage, compose)
	}
	// postgres keeps its major pinned — a major bump is a data migration —
	// but must not pin a minor, or patch releases never arrive. The database
	// and its backup loop run the same one: pg_dump refuses a newer server.
	if n := strings.Count(compose, "    image: "+standard.PostgresImage+"\n"); n != 2 {
		t.Errorf("compose runs %s on %d services, want the database and backup", standard.PostgresImage, n)
	}
	pinnedPostgres := regexp.MustCompile(`image:\s*postgres:\d+\.\d+`)
	if m := pinnedPostgres.FindString(compose); m != "" {
		t.Errorf("compose pins a postgres minor (%s); pin the major only, e.g. %s", m, standard.PostgresImage)
	}
}

// Regenerating a compose file whose database is on an older major must keep
// it: the new major can't read the data, and moving it is postgres-upgrade's.
func TestComposeKeepsAnExistingPostgresImage(t *testing.T) {
	p := testParams()
	p.PostgresImage = "postgres:18-alpine"
	files, err := Generate(p)
	if err != nil {
		t.Fatal(err)
	}
	compose := files[0].Content
	if n := strings.Count(compose, "    image: postgres:18-alpine\n"); n != 2 {
		t.Errorf("postgres:18-alpine on %d services, want 2\n---\n%s", n, compose)
	}
	if strings.Contains(compose, standard.PostgresImage) {
		t.Errorf("compose names %s as well", standard.PostgresImage)
	}
}

func TestExistingPostgresImage(t *testing.T) {
	for in, want := range map[string]string{
		"    image: postgres:18-alpine\n":            "postgres:18-alpine",
		"    image: \"postgres:17\"   # pinned\n":    "postgres:17",
		"    image: docker.io/library/postgres:16\n": "docker.io/library/postgres:16",
		"    image: postgres\n":                      "postgres",
		"    image: postgrest/postgrest:v12\n":       "",
		"    image: nginx:1.31-alpine\n":             "",
	} {
		if got := ExistingPostgresImage(in); got != want {
			t.Errorf("ExistingPostgresImage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestComposeKeepsDatabaseOnPgdata(t *testing.T) {
	files, err := Generate(testParams())
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	compose := files[0].Content
	for _, want := range []string{"      - pgdata:/var/lib/postgresql\n", "\nvolumes:\n  pgdata:\n"} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose file missing %q\n---\n%s", want, compose)
		}
	}
	if strings.Contains(compose, "postgres-data") {
		t.Error("compose file still mentions postgres-data")
	}
	if got := ExistingDataVolume(compose); got != "pgdata" {
		t.Errorf("ExistingDataVolume of a generated file = %q, want pgdata", got)
	}
}

// Regenerating a compose file that was deployed under another key must keep
// it: the key names the volume, and a new one starts on an empty database.
func TestComposeKeepsAnExistingDataVolume(t *testing.T) {
	p := testParams()
	p.DataVolume = "postgres-data"
	files, err := Generate(p)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	compose := files[0].Content
	if !strings.Contains(compose, "      - postgres-data:/var/lib/postgresql\n") || !strings.Contains(compose, "\n  postgres-data:\n") {
		t.Errorf("compose file does not keep postgres-data\n---\n%s", compose)
	}
	if strings.Contains(compose, "pgdata") {
		t.Error("compose file declares pgdata as well")
	}
}

func TestExistingDataVolume(t *testing.T) {
	cases := map[string]string{
		"      - postgres-data:/var/lib/postgresql\n":      "postgres-data",
		"      - pgdata:/var/lib/postgresql/data   # db\n": "pgdata",
		"      - \"db_vol:/var/lib/postgresql/\"\n":        "db_vol",
		"      - pgdata:/var/lib/postgresql:rw\n":          "pgdata",
		"      - ./data:/var/lib/postgresql\n":             "", // a bind mount names no volume
		"      - postgres-backups:/backups\n":              "",
		"      - pgdata:/var/lib/postgresql/18/docker\n":   "",
	}
	for in, want := range cases {
		if got := ExistingDataVolume(in); got != want {
			t.Errorf("ExistingDataVolume(%q) = %q, want %q", in, got, want)
		}
	}
}

// The recovery workflow takes text from whoever starts it. Interpolated into
// a run: or script: block, ${{ inputs.x }} would be shell injection; it has to
// arrive as an environment variable and be checked before it is used.
func TestSSHAccessWorkflowKeepsInputsOutOfScripts(t *testing.T) {
	w, err := SSHAccessWorkflowFor("kuniel")
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range []string{"run: |", "script: |"} {
		i := strings.Index(w, block)
		if i < 0 {
			t.Fatalf("workflow has no %q block", block)
		}
		body := w[i:]
		if j := strings.Index(body[len(block):], "\n      - "); j >= 0 {
			body = body[:len(block)+j]
		}
		if strings.Contains(body, "${{") {
			t.Errorf("%s block interpolates an expression:\n%s", block, body)
		}
	}
	for _, want := range []string{
		"workflow_dispatch:",
		"envs: GH_USER,PUB_KEY,SERVER_USER",
		"sudo -n serv-kun ssh keys add --name kuniel \"$@\"",
		// serv-kun before 1.5.6 exits 0 on 'ssh keys --help' (it prints the
		// ssh help), so only output unique to 'ssh keys add' tells them apart.
		"sudo -n serv-kun ssh keys add --help 2>/dev/null | grep -q -- '--github'",
		// The fallback for those servers checks each key with ssh-keygen.
		"ssh-keygen -lf -",
		"ssh-keygen -t ed25519 -f ~/.ssh/kuniel -C",
		"~/.ssh/kuniel.pub",
		"*PRIVATE*)",
		"permissions:\n  contents: read",
	} {
		if !strings.Contains(w, want) {
			t.Errorf("workflow missing %q", want)
		}
	}
	if strings.Contains(w, "\t") {
		t.Error("YAML must not contain tabs")
	}
}

func TestSSHAccessWorkflowNamesKeysAfterTheServer(t *testing.T) {
	files, err := Generate(testParams())
	if err != nil {
		t.Fatal(err)
	}
	var workflow, doc string
	for _, f := range files {
		switch f.Path {
		case SSHAccessWorkflowPath:
			workflow = f.Content
		case "DEPLOY.md":
			doc = f.Content
		}
	}
	for _, c := range []string{workflow, doc} {
		if !strings.Contains(c, "ssh-keygen -t ed25519 -f ~/.ssh/myapp ") || strings.Contains(c, "id_ed25519") {
			t.Errorf("want the key named after the app (~/.ssh/myapp), not id_ed25519:\n%s", c)
		}
	}
	if strings.Contains(workflow, "__NAME__") {
		t.Error("placeholder left in the workflow")
	}
	for _, bad := range []string{"", "has space", "a/b", "-lead", "x;rm"} {
		if _, err := SSHAccessWorkflowFor(bad); err == nil {
			t.Errorf("SSHAccessWorkflowFor(%q) accepted", bad)
		}
	}
}
