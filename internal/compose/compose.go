// Package compose wraps `docker compose` invocations against a specific
// project directory, compose file, and env file — the shape every command
// in the springboot wizard needs to run against a docker-compose.prod.yml
// project like Kuniel's.
package compose

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Project identifies a docker-compose project on disk.
type Project struct {
	Dir     string // directory containing the compose file (cwd for the command)
	File    string // e.g. "docker-compose.prod.yml"
	EnvFile string // e.g. ".env.prod"
	// NoOverride leaves OverrideFile out, to read the stack as its
	// repository defines it.
	NoOverride bool
}

// OverrideFile is the compose file serv-kun keeps next to a stack's own for
// what belongs to the server rather than to the repository: running behind
// the server's shared front proxy, and the app's memory limit (see
// `springboot edge`). It is not in the repository, so the `git pull` a deploy
// runs leaves it alone, and every compose command serv-kun runs includes it
// when it is there.
const OverrideFile = "serv-kun.override.yml"

// Files lists the project's compose files, in the order compose merges them.
func (p Project) Files() []string {
	files := []string{p.File}
	if p.HasOverride() {
		files = append(files, OverrideFile)
	}
	return files
}

// HasOverride reports whether the stack has an OverrideFile in use.
func (p Project) HasOverride() bool {
	if p.NoOverride {
		return false
	}
	_, err := os.Stat(filepath.Join(p.Dir, OverrideFile))
	return err == nil
}

// Args builds the full "docker compose ..." argument list for extra —
// pulled out from command() so the construction logic is testable without
// actually invoking docker.
func (p Project) Args(extra ...string) []string {
	return p.ArgsWith(nil, extra...)
}

// ArgsWith is Args with more compose files merged in after the project's.
func (p Project) ArgsWith(moreFiles []string, extra ...string) []string {
	base := []string{"compose"}
	for _, f := range append(p.Files(), moreFiles...) {
		base = append(base, "-f", f)
	}
	base = append(base, "--env-file", p.EnvFile)
	return append(base, extra...)
}

// CommandLine is the command a person would type, from the project's
// directory, to run args against it.
func (p Project) CommandLine(args ...string) string {
	return "sudo docker " + strings.Join(p.Args(args...), " ")
}

func (p Project) command(args ...string) *exec.Cmd {
	cmd := exec.Command("docker", p.Args(args...)...)
	cmd.Dir = p.Dir
	return cmd
}

// Run streams a compose command's stdout/stderr to the current process —
// use for anything the operator should watch live (up, pull, logs -f).
func (p Project) Run(args ...string) error {
	cmd := p.command(args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

// Output runs a compose command and returns its combined, trimmed output —
// for showing to a person, or for picking an error message out of. Never
// parse it: compose writes warnings to stderr ("the attribute `version` is
// obsolete" on every command, for any compose file that still has one), and
// they arrive mixed in. Use Stdout for anything read by code.
func (p Project) Output(args ...string) (string, error) {
	out, err := p.command(args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Stdout runs a compose command and returns its trimmed stdout alone. stderr
// goes into the error when the command fails, and is dropped when it doesn't.
func (p Project) Stdout(args ...string) (string, error) {
	cmd := p.command(args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return strings.TrimSpace(string(out)), fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// ContainerID returns the container ID for a compose service, including one
// that has already exited or is crash-looping. Stopped containers count on
// purpose: the reason to look up an ID at all is usually to recover what a
// *failed* container was started from, and -q alone would skip exactly that
// case. Compose keeps one container per service unless it was scaled, so the
// first line is normally the only line.
func (p Project) ContainerID(service string) (string, error) {
	// Stdout, not Output: with a warning on stderr, the first line of the
	// combined output is the warning, and it was taken for the container ID
	// — which silently disabled rollback and the postgres guard.
	out, err := p.Stdout("ps", "-aq", service)
	if err != nil {
		return "", fmt.Errorf("compose ps -aq %s: %w", service, err)
	}
	id := strings.SplitN(out, "\n", 2)[0]
	if id == "" {
		return "", fmt.Errorf("service %q has no container", service)
	}
	return id, nil
}

// dockerStdout runs docker and returns its trimmed stdout alone, for output
// that is parsed: the CLI prints warnings (a config file it can't read, for
// one) on stderr, and they must not become part of an ID.
func dockerStdout(args ...string) (string, error) {
	cmd := exec.Command("docker", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// ImageID returns the image ID (sha256:...) a container was started from —
// stable even after a new image is pulled and a floating tag (e.g. :latest)
// is repointed, which is what makes rollback possible.
func ImageID(containerID string) (string, error) {
	out, err := dockerStdout("inspect", "--format", "{{.Image}}", containerID)
	if err != nil {
		return "", fmt.Errorf("docker inspect %s: %w", containerID, err)
	}
	return out, nil
}

// LocalImageID returns the image ID that a local image reference currently
// resolves to. Comparing it against the ID a container was started from is
// what separates "the pull brought a new build" from "the tag hasn't moved" —
// and in the latter case there is no earlier image to roll back to.
func LocalImageID(imageRef string) (string, error) {
	out, err := dockerStdout("image", "inspect", "--format", "{{.Id}}", imageRef)
	if err != nil {
		return "", fmt.Errorf("docker image inspect %s: %w", imageRef, err)
	}
	return out, nil
}

// UserSpec returns an image's configured USER verbatim: "" for an image that
// runs as root, or whatever the Dockerfile set ("1001", "appuser",
// "appuser:appgroup").
func UserSpec(imageRef string) (string, error) {
	out, err := dockerStdout("image", "inspect", "--format", "{{.Config.User}}", imageRef)
	if err != nil {
		return "", fmt.Errorf("docker image inspect %s: %w", imageRef, err)
	}
	return out, nil
}

// ImageUserIDs reports the numeric uid/gid a container started from imageRef
// runs as — the numbers a host-side chown needs to hand a bind-mounted file to
// that container. USER is usually a name, and only the image's own passwd file
// knows what it resolves to, so the numbers are read by running id(1) inside
// it rather than guessed from the inspect output.
func ImageUserIDs(imageRef string) (int, int, error) {
	spec, err := UserSpec(imageRef)
	if err != nil {
		return 0, 0, err
	}
	if isRootSpec(spec) {
		return 0, 0, nil
	}

	uid, uidErr := idInImage(imageRef, "-u")
	gid, gidErr := idInImage(imageRef, "-g")
	if uidErr == nil && gidErr == nil {
		return uid, gid, nil
	}
	// Distroless-style images ship no id(1). A numeric USER still tells us
	// everything we need; a named one there is genuinely unresolvable.
	if specUID, specGID, ok := parseNumericUserSpec(spec); ok {
		return specUID, specGID, nil
	}
	if uidErr != nil {
		return 0, 0, fmt.Errorf("resolve USER %q of %s: %w", spec, imageRef, uidErr)
	}
	return 0, 0, fmt.Errorf("resolve USER %q of %s: %w", spec, imageRef, gidErr)
}

// idInImage runs id(1) as the image's own USER. -u and -g are asked for one at
// a time because bare id(1) answers with "uid=1001(appuser) gid=1001(appgroup)
// groups=..." — a single number per call needs no parsing to go wrong.
func idInImage(imageRef, flag string) (int, error) {
	cmd := exec.Command("docker", "run", "--rm", "--network", "none",
		"--entrypoint", "id", imageRef, flag)
	// Stdout only: docker writes warnings (a platform mismatch, say) to stderr,
	// and a combined stream would leave the number we came for unparseable.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("docker run --entrypoint id %s: %w\n%s", imageRef, err, stderr.String())
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("parse `id %s` output %q: %w", flag, out, err)
	}
	return n, nil
}

// isRootSpec covers every way an image can say "root", including the empty
// spec Docker reports when the Dockerfile never set USER at all.
func isRootSpec(spec string) bool {
	switch spec {
	case "", "0", "root", "0:0", "root:root":
		return true
	}
	return false
}

// parseNumericUserSpec pulls uid/gid out of a numeric spec ("1001",
// "1001:1001"). A spec naming a user or group instead can't be resolved
// without the image's passwd file, and reports ok=false.
func parseNumericUserSpec(spec string) (int, int, bool) {
	user, group, hasGroup := strings.Cut(spec, ":")
	uid, err := strconv.Atoi(user)
	if err != nil {
		return 0, 0, false
	}
	if !hasGroup {
		// The container's real gid comes from the image's passwd entry for
		// this uid, which is exactly what we couldn't read. Mirroring the uid
		// costs nothing: the files stay 0700/0600, where only the owner bits
		// decide anything.
		return uid, uid, true
	}
	gid, err := strconv.Atoi(group)
	if err != nil {
		return uid, uid, true
	}
	return uid, gid, true
}

// Tag re-points imageRef (e.g. "ghcr.io/org/app:latest") at imageID — used to
// roll back by making the next `up` pick up the old image without re-pulling.
func Tag(imageID, imageRef string) error {
	out, err := exec.Command("docker", "tag", imageID, imageRef).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker tag %s %s: %w\n%s", imageID, imageRef, err, out)
	}
	return nil
}

// ImageCreated returns when a local image was built — not when it was pulled.
// A tag that pulls fresh and is still old has stopped being rebuilt.
func ImageCreated(imageRef string) (time.Time, error) {
	out, err := dockerStdout("image", "inspect", "--format", "{{.Created}}", imageRef)
	if err != nil {
		return time.Time{}, fmt.Errorf("docker image inspect %s: %w", imageRef, err)
	}
	return time.Parse(time.RFC3339Nano, out)
}
