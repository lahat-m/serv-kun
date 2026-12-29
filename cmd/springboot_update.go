package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lahat-m/serv-kun/internal/autoupdate"
	"github.com/lahat-m/serv-kun/internal/compose"
	"github.com/lahat-m/serv-kun/internal/standard"
	"github.com/lahat-m/serv-kun/internal/system"
	"github.com/spf13/cobra"
)

var springbootUpdateCmd = &cobra.Command{
	Use:   "update",
	Short: "Pull patched images for nginx, postgres and certbot, and recreate what changed",
	Long: `Pull the latest images for every service except the app — nginx, postgres,
certbot and anything else the compose file runs — and recreate the containers
whose image changed. A night with no new patches changes nothing.

A tag such as postgres:19-alpine or nginx:1.31-alpine keeps receiving
security fixes, but a server only gets them by pulling it again; deploy pulls
the app alone, so without this the rest of the stack stays on whatever setup
first downloaded.

The app is left out on purpose: it is updated by ` + "`springboot deploy`" + `,
which health-checks the new image and rolls back if it fails.

Postgres stays on the major version its tag names (19 in postgres:19-alpine),
so only patch releases arrive, which need no migration.

It also says where the stack is behind serv-kun's standard (` + standard.PostgresImage + ` on the
` + standard.DataVolume + ` volume, ` + standard.NginxImage + `), and what moves it there.

An image that is still old right after a fresh pull comes from a tag that
has stopped being updated, and is reported with a tag that hasn't.

With --schedule, installs a systemd timer that runs this every night at
` + autoupdate.StackUpdateTime + ` (server time) instead of running it now.`,
	Args: cobra.NoArgs,
	RunE: runSpringbootUpdate,
}

func init() {
	springbootUpdateCmd.Flags().Bool("schedule", false, "install the nightly timer for this stack instead of updating now")
}

func runSpringbootUpdate(cmd *cobra.Command, _ []string) error {
	requireRoot(cmd)
	proj, err := absProject(projectFromFlags(cmd))
	if err != nil {
		return err
	}

	if schedule, _ := cmd.Flags().GetBool("schedule"); schedule {
		printBanner("springboot update --schedule")
		return scheduleStackUpdates(proj)
	}
	unlock, err := lockStack(proj, "springboot update")
	defer unlock()
	if err != nil {
		return err
	}

	printBanner("springboot update")
	warnProjectNameCollision(proj)

	cfg, err := composeConfig(proj)
	if err != nil {
		return err
	}
	services := cfg.pullable("app")
	if len(services) == 0 {
		return fmt.Errorf("%s has no services besides app to update", proj.File)
	}

	before := containerImages(proj, services)

	fmt.Printf("Pulling: %s\n", strings.Join(services, ", "))
	if out, err := proj.Output(append([]string{"pull", "--ignore-buildable"}, services...)...); err != nil {
		fmt.Println(out)
		return fmt.Errorf("pull failed — nothing was recreated: %w", err)
	}

	// Checked after the pull, so the new image's own PG_MAJOR is known. This
	// runs unattended at night: a compose file changed by hand or by a
	// dependency bot must not become an empty database before anyone looks.
	blocked := guardPostgres(proj, cfg, services)
	if len(blocked) > 0 {
		reportPostgresGuard(blocked)
		var safe []string
		for _, svc := range services {
			if _, held := blocked[svc]; !held {
				safe = append(safe, svc)
			}
		}
		services = safe
		fmt.Println()
	}

	// Only the listed services, and none of their dependencies: nginx
	// depends on app, and app is deploy's to change.
	if len(services) > 0 {
		if out, err := proj.Output(append([]string{"up", "-d", "--no-deps"}, services...)...); err != nil {
			fmt.Println(out)
			return fmt.Errorf("compose up: %w", err)
		}
	}

	after := containerImages(proj, services)
	var recreated []string
	for _, svc := range services {
		if after[svc] != "" && after[svc] != before[svc] {
			recreated = append(recreated, svc)
		}
	}
	if len(recreated) == 0 {
		fmt.Println("✓ Everything was already on the latest image — nothing recreated")
	} else {
		fmt.Printf("✓ Recreated on a newer image: %s\n", strings.Join(recreated, ", "))
	}

	warnStaleImages(cfg, services)
	printStandardNotes(cfg)
	refreshEdge()

	// Fail the run, so a held-back database shows in `systemctl --failed`
	// and the timer's journal rather than only in output nobody reads.
	if len(blocked) > 0 {
		return fmt.Errorf("left %s as it is: the compose file would start it on an empty database",
			strings.Join(sortedKeys(blocked), ", "))
	}
	return nil
}

// absProject makes the project directory absolute: --dir defaults to ".",
// which means nothing to a systemd unit.
func absProject(proj compose.Project) (compose.Project, error) {
	dir, err := filepath.Abs(proj.Dir)
	if err != nil {
		return proj, err
	}
	proj.Dir = dir
	return proj, nil
}

// stackConfig is the part of `docker compose config` this needs.
type stackConfig struct {
	Name     string                  `json:"name"`
	Services map[string]stackService `json:"services"`
	// Volumes maps each volume key to its real name (<project>_<key>, or
	// whatever `name:` overrides it with).
	Volumes map[string]struct {
		Name     string `json:"name"`
		External bool   `json:"external"`
	} `json:"volumes"`
}

type stackService struct {
	Image string          `json:"image"`
	Build json.RawMessage `json:"build"`
	// Environment values are null for a variable passed through unset.
	Environment map[string]*string `json:"environment"`
	Entrypoint  []string           `json:"entrypoint"`
	Command     []string           `json:"command"`
	Volumes     []struct {
		Type   string `json:"type"`
		Source string `json:"source"`
		Target string `json:"target"`
	} `json:"volumes"`
	Ports []struct {
		Target    int    `json:"target"`
		Published string `json:"published"`
	} `json:"ports"`
	// Networks has a key for each network the service is on; compose fills
	// in "default" for a service that names none.
	Networks      map[string]json.RawMessage `json:"networks"`
	ContainerName string                     `json:"container_name"`
}

// publishes reports whether the service publishes container port target on
// the host.
func (s stackService) publishes(target int) bool {
	for _, p := range s.Ports {
		if p.Target == target && p.Published != "" {
			return true
		}
	}
	return false
}

// pullable lists the services that run a registry image, sorted, leaving out
// skip and anything that is only built locally.
func (c stackConfig) pullable(skip string) []string {
	var out []string
	for name, svc := range c.Services {
		if name == skip || svc.Image == "" || len(svc.Build) > 0 {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// composeConfig reads the fully resolved compose config, env file applied.
func composeConfig(proj compose.Project) (stackConfig, error) {
	var cfg stackConfig
	out, err := proj.Stdout("config", "--format", "json")
	if err != nil {
		return cfg, fmt.Errorf("docker compose config: %w\n%s", err, out)
	}
	// compose can print warnings ahead of the JSON.
	if i := strings.Index(out, "{"); i > 0 {
		out = out[i:]
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		return cfg, fmt.Errorf("reading docker compose config: %w", err)
	}
	return cfg, nil
}

// containerImages maps each service to the image ID its container runs, ""
// for one with no container.
func containerImages(proj compose.Project, services []string) map[string]string {
	ids := map[string]string{}
	for _, svc := range services {
		if cid, err := proj.ContainerID(svc); err == nil {
			if id, err := compose.ImageID(cid); err == nil {
				ids[svc] = id
			}
		}
	}
	return ids
}

// warnStaleImages names any image that is old even though it was just pulled
// — the signature of a tag nobody rebuilds any more, such as nginx:1.27-alpine
// once the 1.27 branch closed. Pulling it nightly changes nothing; only a
// different tag does.
func warnStaleImages(cfg stackConfig, services []string) {
	seen := map[string]bool{}
	now := time.Now()
	for _, svc := range services {
		image := cfg.Services[svc].Image
		if seen[image] {
			continue
		}
		seen[image] = true

		created, err := compose.ImageCreated(image)
		if err != nil || !autoupdate.Stale(created, now) {
			continue
		}
		fmt.Printf("\n⚠ %s (%s) was built %s and is still the newest build of its tag.\n",
			image, svc, created.Format("2006-01-02"))
		fmt.Println("  That tag isn't receiving security fixes any more, so pulling it again won't help.")
		if repl := autoupdate.Replacement(image); repl != "" {
			fmt.Printf("  Change it to %s in the compose file (in your app's repo, then pull it here).\n", repl)
		} else if strings.HasPrefix(image, "postgres") {
			fmt.Println("  For postgres a newer major version means a dump and restore, not just a new tag.")
		} else {
			fmt.Println("  Switch the compose file to a tag that is still maintained.")
		}
	}
}

// stackUnitName is the systemd unit for proj's nightly refresh.
func stackUnitName(proj compose.Project) (string, error) {
	cfg, err := composeConfig(proj)
	if err != nil {
		return "", err
	}
	return autoupdate.StackUnitName(cfg.Name), nil
}

// scheduleStackUpdates installs (or rewrites) the nightly timer for proj.
func scheduleStackUpdates(proj compose.Project) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemctl not found — scheduling needs systemd")
	}
	cfg, err := composeConfig(proj)
	if err != nil {
		return err
	}
	servKun, err := servKunPath()
	if err != nil {
		return err
	}

	unit := autoupdate.StackUnitName(cfg.Name)
	execStart := autoupdate.SystemdQuote([]string{
		servKun, "springboot", "update",
		"--dir", proj.Dir,
		"--compose-file", proj.File,
		"--env-file", proj.EnvFile,
	})
	service, timer := autoupdate.StackUnits(cfg.Name, execStart)

	for path, content := range map[string]string{
		"/etc/systemd/system/" + unit + ".service": service,
		"/etc/systemd/system/" + unit + ".timer":   timer,
	} {
		if err := system.AtomicWriteFile(path, []byte(content), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	if err := system.RunCmd("systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	if err := system.RunCmd("systemctl", "enable", "--now", unit+".timer"); err != nil {
		return fmt.Errorf("enable %s.timer: %w", unit, err)
	}

	fmt.Printf("✓ Nightly image updates scheduled for the %s stack: %s.timer\n", cfg.Name, unit)
	fmt.Printf("  Runs at %s plus up to %s, server time (%s).\n",
		autoupdate.StackUpdateTime, autoupdate.StackUpdateSpread, serverTimezone())
	fmt.Printf("  What it did:  journalctl -u %s.service\n", unit)
	fmt.Println("  Run it now:   sudo serv-kun springboot update")
	return nil
}

// warnUnscheduledUpdates points a deploy at the timer when this stack has
// none — deployments set up before it existed never got one.
func warnUnscheduledUpdates(proj compose.Project) {
	proj, err := absProject(proj)
	if err != nil {
		return
	}
	unit, err := stackUnitName(proj)
	if err != nil {
		return
	}
	if _, err := os.Stat("/etc/systemd/system/" + unit + ".timer"); err == nil {
		return
	}
	fmt.Println("⚠ nginx, postgres and certbot aren't updated automatically on this stack,")
	fmt.Println("  so they keep the images first pulled at setup. Schedule nightly updates with:")
	fmt.Printf("    cd %s && sudo serv-kun springboot update --schedule\n\n", proj.Dir)
}

func serverTimezone() string {
	out, err := exec.Command("timedatectl", "show", "-p", "Timezone", "--value").Output()
	if tz := strings.TrimSpace(string(out)); err == nil && tz != "" {
		return tz
	}
	return time.Now().Format("MST")
}
