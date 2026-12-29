package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lahat-m/serv-kun/internal/bundle"
	"github.com/lahat-m/serv-kun/internal/compose"
	"github.com/lahat-m/serv-kun/internal/edge"
	"github.com/lahat-m/serv-kun/internal/envfile"
	"github.com/lahat-m/serv-kun/internal/healthcheck"
	"github.com/lahat-m/serv-kun/internal/pgupgrade"
	"github.com/lahat-m/serv-kun/internal/system"
	"github.com/spf13/cobra"
)

var springbootImportCmd = &cobra.Command{
	Use:   "import",
	Short: "Bring a stack up on this server from what export packed on another, data and all",
	Long: `Bring a stack up on this server from the bundle 'springboot export' wrote on
another: run it in a checkout of the same repository (sudo serv-kun repo
clone), before DNS points here.

In order, stopping at the first thing that is wrong:

  1. Reads the whole bundle and checks it, before changing anything: one cut
     short on the way is refused.
  2. Puts back the env file and certs/. A file already here that differs from
     the bundle's stops it — that is a different stack, or one imported
     before (see --replace).
  3. Pulls the stack's images, then starts the database alone and loads the
     dump into it, before the app ever runs — an app started on an empty
     database creates tables the dump then trips over. Every table has to
     come out with the rows the dump has.
  4. Puts the TLS certificates back, so the site needn't wait for new ones.
  5. Joins this server's front proxy when it has one (and with --memory when
     it has none), starts the stack, and checks the app's health endpoint by
     asking this server's nginx directly: DNS still leads to the old server.
  6. Schedules the nightly image updates, and says what to switch over.

--replace loads the bundle over what an earlier import of the same stack put
here: the database is dropped and loaded again, and each file that differs is
kept as <name>.bak.<time>.`,
	Example: `  cd /opt/kuniel && sudo serv-kun springboot import --from /root/kuniel-20261229-101500.tar.gz
  sudo serv-kun springboot import --dir /opt/kuniel --from - --memory 832m < kuniel.tar.gz
  sudo serv-kun springboot import --from kuniel.tar.gz --replace   # again, with a newer export`,
	Args: cobra.NoArgs,
	RunE: runSpringbootImport,
}

func init() {
	f := springbootImportCmd.Flags()
	f.String("from", "", "the bundle springboot export wrote, or - to read it from standard input")
	f.Bool("replace", false, "load the bundle over what an earlier import of this stack put here")
	f.String("memory", "", "the app's memory limit behind the front proxy, such as 832m (puts the stack behind the proxy even on a server with no other site)")
	f.String("cloudflare", "auto", "accept the site's traffic only from Cloudflare: auto (when its DNS is proxied by Cloudflare), yes or no")
}

const importHealthTimeout = 5 * time.Minute

// tableRowsQuery counts the rows of every ordinary table, exactly: the tables
// a dump holds the data of. CountQuery also counts partitioned tables, whose
// rows are their partitions' and are not in a dump a second time.
var tableRowsQuery = strings.Replace(pgupgrade.CountQuery, "c.relkind IN ('r', 'p')", "c.relkind = 'r'", 1)

func runSpringbootImport(cmd *cobra.Command, _ []string) error {
	requireRoot(cmd)
	from, _ := cmd.Flags().GetString("from")
	replace, _ := cmd.Flags().GetBool("replace")
	var opts edgeOptions
	opts.memory, _ = cmd.Flags().GetString("memory")
	opts.cloudflare, _ = cmd.Flags().GetString("cloudflare")
	if from == "" {
		return errors.New("--from: the bundle springboot export wrote, or - to read it from standard input")
	}
	if from == "-" && stdinIsTerminal() {
		return errors.New("--from - reads the bundle from standard input, which is a terminal here: pipe the bundle in, or give its file")
	}
	if opts.memory != "" {
		if _, err := edge.ParseMemory(opts.memory); err != nil {
			return err
		}
	}
	printBanner("springboot import")

	proj, err := absProject(projectFromFlags(cmd))
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(proj.Dir, proj.File)); err != nil {
		return fmt.Errorf("%s not found — clone the stack's repository first (sudo serv-kun repo clone), and run this "+
			"in it or pass --dir", filepath.Join(proj.Dir, proj.File))
	}
	unlock, err := lockStack(proj, "springboot import")
	defer unlock()
	if err != nil {
		return err
	}

	// ── 1. the bundle ──────────────────────────────────────────────────
	tmp, err := os.MkdirTemp("/var/tmp", "serv-kun-import-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	stopCleanup := removeOnSignal(tmp, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stopCleanup()

	fmt.Println("Reading the bundle...")
	var in io.Reader = os.Stdin
	if from != "-" {
		f, err := os.Open(from)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}
	m, err := bundle.Read(in, tmp)
	if err != nil {
		return err
	}
	if m.Database == nil {
		return errors.New("the bundle holds no database")
	}
	fmt.Printf("✓ %s, exported from %s:%s at %s\n", m.Project, m.Host, m.Dir, m.Created.Local().Format("2006-01-02 15:04 MST"))
	if !m.AppStopped {
		fmt.Println("! The app kept running there after this export: anything it wrote since is not in it.")
	}
	// From here on the work is on this server alone. A connection that drops
	// — this is run over ssh — must not stop it halfway: the rest of what
	// it says is lost, and it finishes anyway.
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)

	if here := gitRepo(proj.Dir); m.Repo != "" && here != "" && here != m.Repo {
		return fmt.Errorf("the bundle is of %s, and %s is a checkout of %s — import it into a checkout of %s",
			m.Repo, proj.Dir, here, m.Repo)
	}
	if !cmd.Flags().Changed("env-file") {
		proj.EnvFile = m.EnvFile
	}

	// ── 2. files ───────────────────────────────────────────────────────
	filesTar := filepath.Join(tmp, bundle.FilesEntry)
	plan, err := bundle.PlanFiles(filesTar, proj.Dir, m.Files)
	if err != nil {
		return err
	}
	if len(plan.Differ) > 0 && !replace {
		return fmt.Errorf("already here, and not as the bundle has them: %s. Is %s the stack the bundle is of? If it "+
			"is — imported before — run this again with --replace, which keeps each old copy as <name>.bak.<time>",
			strings.Join(plan.Differ, ", "), proj.Dir)
	}
	stamp := time.Now().Format("20060102-150405")
	if err := bundle.RestoreFiles(filesTar, proj.Dir, m.Files, replace, stamp); err != nil {
		return err
	}
	if len(plan.Write) == 0 {
		fmt.Printf("✓ %s already here, as the bundle has them\n", strings.Join(m.Files, ", "))
	} else {
		fmt.Printf("✓ Put back %s\n", strings.Join(m.Files, ", "))
	}

	env, err := envfile.Read(filepath.Join(proj.Dir, proj.EnvFile))
	if err != nil {
		return err
	}
	domain := env["APP_DOMAIN"]
	cfg, err := composeConfig(proj)
	if err != nil {
		return err
	}
	db := m.Database
	spec, ok := cfg.Services[db.Service]
	if !ok {
		return fmt.Errorf("the bundle's database is the service %s, and %s here has none", db.Service, proj.File)
	}
	user := envOr(spec, "POSTGRES_USER", "postgres")
	name := envOr(spec, "POSTGRES_DB", user)
	if user != db.User || name != db.Name {
		return fmt.Errorf("the bundle's database is %s of role %s, and the stack here makes %s of role %s",
			db.Name, db.User, name, user)
	}
	for _, key := range m.Volumes {
		if _, ok := cfg.Volumes[key]; !ok {
			return fmt.Errorf("the bundle holds the volume %s, and %s here has no such volume", key, proj.File)
		}
	}
	base := proj
	base.NoOverride = true
	baseCfg, err := composeConfig(base)
	if err != nil {
		return err
	}
	if err := checkStackClashes(proj, baseCfg); err != nil {
		return err
	}
	sites, err := edge.LoadSites()
	if err != nil {
		return err
	}
	if other, ok := edge.Owner(sites, domain, cfg.Name); ok {
		return fmt.Errorf("%s is served here already, by the stack %s (%s)", domain, other.Project, other.Dir)
	}

	// ── 3. images, database ────────────────────────────────────────────
	fmt.Println("\nPulling the stack's images...")
	const loginHint = "A private image needs this server logged in to its registry first — for GitHub's: " +
		"sudo docker login ghcr.io -u <GitHub user>, with a token that can read packages as the password — " +
		"then run this again"
	if err := proj.Run("pull"); err != nil {
		return fmt.Errorf("pull: %w. %s", err, loginHint)
	}
	// compose shrugs off a failed pull of an image it could build, and up
	// would then build the app from source here instead of running the image
	// CI built.
	if img := env["APP_IMAGE"]; img != "" {
		if _, err := compose.LocalImageID(img); err != nil {
			return fmt.Errorf("the app's image %s couldn't be pulled. %s", img, loginHint)
		}
	}

	if replace {
		if running := runningServices(proj, sortedServiceNames(cfg)); len(running) > 0 {
			fmt.Printf("\nStopping %s, to load the bundle over it...\n", strings.Join(running, ", "))
			if out, err := proj.Output("stop"); err != nil {
				return fmt.Errorf("stop the stack: %w\n%s", err, out)
			}
		}
	}

	fmt.Printf("\nStarting %s alone...\n", db.Service)
	if err := requirePostgresUnchanged(proj); err != nil {
		return err
	}
	if err := proj.Run("up", "-d", "--no-deps", db.Service); err != nil {
		return fmt.Errorf("start %s: %w", db.Service, err)
	}
	cid, err := proj.ContainerID(db.Service)
	if err != nil {
		return err
	}
	if err := waitPostgres(cid, pgReadyTimeout); err != nil {
		return err
	}
	verOut, err := psql(cid, user, name, "SHOW server_version_num")
	if err != nil {
		return err
	}
	version, err := bundle.ParseVersionNum(verOut)
	if err != nil {
		return err
	}
	if bundle.MajorOf(version) < bundle.MajorOf(db.ServerVersionNum) {
		return fmt.Errorf("the bundle's database is PostgreSQL %d, and %s here runs %d, which can't load a dump "+
			"from a newer version — use the old server's image in %s", bundle.MajorOf(db.ServerVersionNum), db.Service,
			bundle.MajorOf(version), proj.File)
	}
	tables, err := psql(cid, user, name, userRelationsQuery)
	if err != nil {
		return err
	}
	if tables != "" && !replace {
		return fmt.Errorf("database %s here holds tables already (%s). If an earlier import put them there, run "+
			"this again with --replace to load the bundle over them", name, strings.ReplaceAll(tables, "\n", ", "))
	}
	image, err := compose.ImageID(cid)
	if err != nil {
		return err
	}
	for _, key := range m.Volumes {
		vol := cfg.Volumes[key].Name
		if !volumeExists(vol) {
			continue
		}
		has, err := volumeHasData(vol, image)
		if err != nil {
			return err
		}
		if has && !replace {
			return fmt.Errorf("the volume %s here isn't empty. If an earlier import filled it, run this again with "+
				"--replace to load the bundle's copy over it", vol)
		}
	}

	// ── from here, data is written ─────────────────────────────────────
	for _, key := range m.Volumes {
		vol := cfg.Volumes[key].Name
		fmt.Printf("Putting back volume %s...\n", vol)
		src := filepath.Join(tmp, filepath.FromSlash(bundle.VolumeEntry(key)))
		if err := restoreVolume(vol, key, cfg.Name, image, src, replace); err != nil {
			return err
		}
	}

	dump := filepath.Join(tmp, bundle.DatabaseEntry)
	if tables != "" {
		fmt.Printf("Dropping database %s, to load the bundle's...\n", name)
		for _, q := range []string{
			fmt.Sprintf("DROP DATABASE %s WITH (FORCE)", quoteIdent(name)),
			fmt.Sprintf("CREATE DATABASE %s OWNER %s", quoteIdent(name), quoteIdent(user)),
		} {
			if _, err := psql(cid, user, "template1", q); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
	}
	if len(db.Roles) > 0 {
		script, err := os.ReadFile(filepath.Join(tmp, bundle.RolesEntry))
		if err != nil {
			return err
		}
		fmt.Printf("Creating the roles %s...\n", strings.Join(db.Roles, ", "))
		if err := restoreRoles(cid, user, name, script); err != nil {
			return err
		}
	}
	fmt.Printf("Loading database %s...\n", name)
	if err := restoreDump(cid, user, name, dump, len(db.Roles) > 0); err != nil {
		return err
	}
	rows, err := checkRestored(cid, user, name, dump)
	if err != nil {
		return err
	}
	if _, err := psql(cid, user, name, "ANALYZE"); err != nil {
		fmt.Printf("! ANALYZE failed (%v) — queries may be slow until autovacuum gets to it\n", err)
	}
	fmt.Printf("✓ Loaded, and every table has the rows the dump has (%d tables, %d rows)\n", len(rows), sumCounts(rows))

	// ── 4–5. the rest of the stack ─────────────────────────────────────
	ensureCertsReadable(proj, appImageRef(proj, env["APP_IMAGE"]))
	fmt.Println()
	if err := prepareSharedServer(proj, opts, opts.memory != ""); err != nil {
		return err
	}
	fmt.Println("Starting the stack...")
	if err := requirePostgresUnchanged(proj); err != nil {
		return err
	}
	if err := proj.Run("up", "-d"); err != nil {
		return fmt.Errorf("compose up: %w", err)
	}

	healthy := false
	if nginx := webServer(baseCfg); nginx == "" || domain == "" {
		fmt.Println("! No service publishes port 443, or the env file sets no APP_DOMAIN: not checking the app's health.")
	} else if addr, err := serviceAddr(proj, nginx, 443); err != nil {
		fmt.Printf("! %v: not checking the app's health\n", err)
	} else {
		url := "https://" + domain + "/actuator/health"
		fmt.Printf("\nWaiting for %s to become healthy, asking this server's %s (DNS may still lead elsewhere)...\n", url, nginx)
		if err := healthcheck.WaitHealthyAt(url, addr, importHealthTimeout, 3*time.Second); err != nil {
			fmt.Printf("✗ %s\n", err)
			printAppFailure(proj)
			return fmt.Errorf("the stack is up here with its data, but the app isn't healthy — see above, fix it, " +
				"and run: sudo serv-kun springboot deploy. Don't switch DNS until it is healthy")
		}
		healthy = true
		fmt.Println("✓ Healthy, here")
	}

	fmt.Println()
	if err := scheduleStackUpdates(proj); err != nil {
		fmt.Printf("! Couldn't schedule nightly image updates: %v\n  Retry with: sudo serv-kun springboot update --schedule\n", err)
	}

	// ── 6. what's left ─────────────────────────────────────────────────
	ip, err := system.GetPublicIP()
	if err != nil {
		ip = "this server's address"
	}
	if healthy {
		fmt.Printf("\n✓ %s runs here, with its data.\n", cfg.Name)
	} else {
		fmt.Printf("\n✓ %s is up here, with its data.\n", cfg.Name)
	}
	fmt.Println("\nMANUAL, to switch over:")
	fmt.Printf("  1. Point %s at %s — in Cloudflare, its A record (leave it proxied).\n", firstNonEmpty(domain, "the domain"), ip)
	fmt.Printf("  2. Point the repository's deploys here: in its Settings → Secrets and variables → Actions,\n")
	fmt.Printf("     HETZNER_HOST=%s, HETZNER_SSH_USER=%s, HETZNER_APP_DIR=%s, and HETZNER_SSH_KEY a key\n",
		ip, firstNonEmpty(os.Getenv("SUDO_USER"), "<your user>"), proj.Dir)
	fmt.Println("     that logs in here as that user.")
	fmt.Printf("  3. Once https://%s answers from here, stop the stack on %s.\n", firstNonEmpty(domain, "the site"), m.Host)
	if len(m.DBSettings) > 0 {
		fmt.Println("\n! Not carried over — settings made with ALTER DATABASE or ALTER ROLE ... SET; set them again:")
		for _, s := range m.DBSettings {
			fmt.Printf("    %s\n", s)
		}
	}
	if from != "-" {
		fmt.Printf("\nThe bundle holds the stack's secrets and its whole database: delete %s once you're done.\n", from)
	}
	return nil
}

// restoreDump loads the custom-format dump at path into db — all of it or, on
// the first error, none of it — as user, who owns all of it unless the roles
// were carried over.
func restoreDump(container, user, db, path string, rolesCarried bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var stderr bytes.Buffer
	c := exec.Command("docker", append([]string{"exec", "-i", container}, restoreArgs(user, db, rolesCarried)...)...)
	c.Stdin, c.Stdout, c.Stderr = f, io.Discard, &stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("pg_restore: %w\n%s", err, stderr.String())
	}
	return nil
}

// checkRestored compares the rows of every table in db with the rows the dump
// at path holds for it.
func checkRestored(container, user, db, path string) (pgupgrade.Counts, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var stderr bytes.Buffer
	c := exec.Command("docker", "exec", "-i", container, "pg_restore", "--data-only", "-f", "-")
	c.Stdin, c.Stderr = f, &stderr
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := c.Start(); err != nil {
		return nil, err
	}
	inDump, countErr := bundle.CountCopyRows(out)
	_, _ = io.Copy(io.Discard, out)
	if err := c.Wait(); err != nil {
		return nil, fmt.Errorf("read the dump's data: %w\n%s", err, stderr.String())
	}
	if countErr != nil {
		return nil, fmt.Errorf("count the dump's rows: %w", countErr)
	}
	got, err := psql(container, user, db, tableRowsQuery)
	if err != nil {
		return nil, fmt.Errorf("count the rows loaded: %w", err)
	}
	loaded, err := pgupgrade.ParseCounts(got)
	if err != nil {
		return nil, err
	}
	if diff := pgupgrade.Diff(inDump, loaded); len(diff) > 0 {
		return nil, fmt.Errorf("the database loaded doesn't match the dump:\n    %s", strings.Join(diff, "\n    "))
	}
	return loaded, nil
}

func sumCounts(c pgupgrade.Counts) int64 {
	var n int64
	for _, v := range c {
		n += v
	}
	return n
}

func volumeExists(name string) bool {
	return exec.Command("docker", "volume", "inspect", name).Run() == nil
}

func volumeHasData(name, image string) (bool, error) {
	var stderr bytes.Buffer
	c := exec.Command("docker", "run", "--rm", "--network", "none", "-v", name+":/v:ro",
		"--entrypoint", "ls", image, "-A", "/v")
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return false, fmt.Errorf("look in volume %s: %w\n%s", name, err, stderr.String())
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// restoreVolume fills volume name — compose volume key of project — with the
// tar at src, creating it the way compose would have, emptying it first with
// replace.
func restoreVolume(name, key, project, image, src string, replace bool) error {
	if !volumeExists(name) {
		if err := createComposeVolume(name, project, key); err != nil {
			return err
		}
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	script := "tar -C /v -xf -"
	if replace {
		script = "find /v -mindepth 1 -delete && " + script
	}
	var stderr bytes.Buffer
	c := exec.Command("docker", "run", "--rm", "-i", "--network", "none", "-v", name+":/v",
		"--entrypoint", "sh", image, "-c", script)
	c.Stdin, c.Stderr = f, &stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("fill volume %s: %w\n%s", name, err, stderr.String())
	}
	return nil
}

// createComposeVolume creates volume name — key of compose project — with
// the labels compose gives its own, so compose takes it as its own.
func createComposeVolume(name, project, key string) error {
	if out, err := exec.Command("docker", "volume", "create",
		"--label", "com.docker.compose.project="+project,
		"--label", "com.docker.compose.volume="+key, name).CombinedOutput(); err != nil {
		return fmt.Errorf("create volume %s: %w\n%s", name, err, out)
	}
	return nil
}

// webServer is the service that publishes port 443, "" for none.
func webServer(cfg stackConfig) string {
	for _, name := range sortedServiceNames(cfg) {
		if cfg.Services[name].publishes(443) {
			return name
		}
	}
	return ""
}

// serviceAddr is host:port of service's container on one of its networks,
// which this server reaches directly.
func serviceAddr(proj compose.Project, service string, port int) (string, error) {
	cid, err := proj.ContainerID(service)
	if err != nil {
		return "", err
	}
	out, err := exec.Command("docker", "inspect", "--format",
		"{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", cid).Output()
	if err != nil {
		return "", fmt.Errorf("the address of %s: %w", service, err)
	}
	ips := strings.Fields(string(out))
	if len(ips) == 0 {
		return "", fmt.Errorf("%s has no address", service)
	}
	return fmt.Sprintf("%s:%d", ips[0], port), nil
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
