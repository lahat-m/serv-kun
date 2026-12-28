package cmd

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/lahat-m/serv-kun/internal/compose"
)

// portHolder is a container publishing a host port.
type portHolder struct {
	Name    string // container name
	Project string // its compose project, or ""
	Dir     string // the project's directory, or ""
}

func (h portHolder) String() string {
	switch {
	case h.Project != "" && h.Dir != "":
		return fmt.Sprintf("%s (stack %s in %s)", h.Name, h.Project, h.Dir)
	case h.Project != "":
		return fmt.Sprintf("%s (stack %s)", h.Name, h.Project)
	}
	return h.Name
}

// portHolders lists the containers that publish host port p.
func portHolders(p int) []portHolder {
	out, err := exec.Command("docker", "ps", "--filter", "publish="+strconv.Itoa(p), "--format",
		`{{.Names}}	{{.Label "com.docker.compose.project"}}	{{.Label "com.docker.compose.project.working_dir"}}`).Output()
	if err != nil {
		return nil
	}
	var hs []portHolder
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 3 && f[0] != "" {
			hs = append(hs, portHolder{Name: f[0], Project: f[1], Dir: f[2]})
		}
	}
	return hs
}

// portListening reports whether something on the host listens on TCP port
// p — docker's proxy for a published port included.
func portListening(p int) bool {
	for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(file)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			// sl local_address rem_address st ...; st 0A is LISTEN.
			if len(fields) < 4 || fields[3] != "0A" {
				continue
			}
			_, port, ok := strings.Cut(fields[1], ":")
			if !ok {
				continue
			}
			if n, err := strconv.ParseInt(port, 16, 32); err == nil && int(n) == p {
				f.Close()
				return true
			}
		}
		f.Close()
	}
	return false
}

// webPortsTakenBy says what keeps a stack in proj from publishing 80 and 443
// itself, or "" when they are free or its own. allowed names containers
// that may hold them.
func webPortsTakenBy(project string, allowed ...string) string {
	var reasons []string
	for _, p := range []int{80, 443} {
		holders := portHolders(p)
		for _, h := range holders {
			if h.Project == project || contains(allowed, h.Name) {
				continue
			}
			reasons = append(reasons, fmt.Sprintf("port %d: %s", p, h))
		}
		if len(holders) == 0 && portListening(p) {
			reasons = append(reasons, fmt.Sprintf("port %d: a program outside docker (see: sudo ss -ltnp 'sport = :%d')", p, p))
		}
	}
	return strings.Join(dedupe(reasons), "; ")
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// checkStackClashes refuses a stack that would collide with another one on
// this server: a container name another stack already uses (compose then
// fails, or worse, with `--force-recreate`, replaces the other stack's
// container), or the same compose project name from another directory (the
// two stacks would be one project to compose, and each `up` would take the
// other's containers over).
func checkStackClashes(proj compose.Project, cfg stackConfig) error {
	here := realDir(proj.Dir)
	var problems []string

	out, err := exec.Command("docker", "ps", "-a", "--filter", "label=com.docker.compose.project="+cfg.Name,
		"--format", `{{.Label "com.docker.compose.project.working_dir"}}`).Output()
	if err == nil {
		for _, dir := range strings.Fields(string(out)) {
			if realDir(dir) != here {
				problems = append(problems, fmt.Sprintf("the compose project name %q is the stack's in %s as well — "+
					"give one of them another with a top-level name: in its compose file", cfg.Name, dir))
				break
			}
		}
	}

	for _, svc := range sortedServiceNames(cfg) {
		name := cfg.Services[svc].ContainerName
		if name == "" {
			continue
		}
		out, err := exec.Command("docker", "inspect", "--format",
			`{{index .Config.Labels "com.docker.compose.project"}}	{{index .Config.Labels "com.docker.compose.project.working_dir"}}`, name).Output()
		if err != nil {
			continue // no such container
		}
		owner, dir, _ := strings.Cut(strings.TrimSpace(string(out)), "\t")
		if owner == cfg.Name && realDir(dir) == here {
			continue
		}
		where := "outside compose"
		if owner != "" {
			where = fmt.Sprintf("by stack %s in %s", owner, dir)
		}
		problems = append(problems, fmt.Sprintf("container name %s (service %s) is taken %s — change container_name: in %s",
			name, svc, where, proj.File))
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("this stack would collide with another on this server:\n  - %s", strings.Join(problems, "\n  - "))
}

func realDir(d string) string {
	if r, err := filepath.EvalSymlinks(d); err == nil {
		return filepath.Clean(r)
	}
	return filepath.Clean(d)
}
