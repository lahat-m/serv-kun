package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The hand-over command must give the checkout to the user while leaving
// certs/ and .env.prod* alone. Run it for real (as the current user, chowning
// to itself) against a tree shaped like a deployed stack, and check that find
// visits everything except those.
func TestHandOverCommandSkipsCertsAndEnvFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my app") // a space, to exercise quoting
	for _, f := range []string{"docker-compose.prod.yml", "certs/private.pem", ".env.prod", ".env.prod.bak.20261206", "src/Main.java"} {
		path := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cmdline := handOverCommand("someone", dir)
	if !strings.HasPrefix(cmdline, "sudo find ") {
		t.Fatalf("unexpected command: %s", cmdline)
	}
	// Swap the chown for a print, and drop sudo, to see what it would touch.
	probe := strings.TrimPrefix(cmdline, "sudo ")
	probe = strings.Replace(probe, "-exec chown someone:someone {} +", "-print", 1)
	out, err := exec.Command("sh", "-c", probe).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", probe, err, out)
	}

	touched := string(out)
	for _, want := range []string{"docker-compose.prod.yml", "src/Main.java"} {
		if !strings.Contains(touched, want) {
			t.Errorf("hand-over skips %s, which the user needs to own:\n%s", want, touched)
		}
	}
	for _, keep := range []string{"certs", "private.pem", ".env.prod"} {
		if strings.Contains(touched, keep) {
			t.Errorf("hand-over would chown %s:\n%s", keep, touched)
		}
	}
}
