//go:build docker

package compose

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// A compose file with the obsolete top-level `version:` key makes compose
// print a warning on stderr for every command. ContainerID read the combined
// output and took that warning for the container ID, which silently turned
// off deploy's rollback and the postgres guard on any such stack.
func TestContainerIDIgnoresComposeWarnings(t *testing.T) {
	dir := t.TempDir()
	compose := "version: \"3.8\"\nname: servkun-cid-test\nservices:\n  app:\n    image: alpine:3\n    command: [\"sleep\", \"300\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.prod.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env.prod"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	p := Project{Dir: dir, File: "docker-compose.prod.yml", EnvFile: ".env.prod"}
	if out, err := p.Output("up", "-d"); err != nil {
		t.Fatalf("compose up: %v\n%s", err, out)
	}
	t.Cleanup(func() { _, _ = p.Output("down", "-t", "0") })

	if out, _ := p.Output("ps", "-aq", "app"); !regexp.MustCompile("obsolete").MatchString(out) {
		t.Skip("this compose version doesn't warn about `version:` — nothing to guard against")
	}
	id, err := p.ContainerID("app")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{12,64}$`).MatchString(id) {
		t.Fatalf("ContainerID = %q, want a container ID", id)
	}
	if _, err := ImageID(id); err != nil {
		t.Errorf("ImageID of that container: %v", err)
	}
}
