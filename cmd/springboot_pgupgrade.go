package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	survey "github.com/AlecAivazis/survey/v2"
	"github.com/lahat-m/serv-kun/internal/compose"
	"github.com/lahat-m/serv-kun/internal/envfile"
	"github.com/lahat-m/serv-kun/internal/healthcheck"
	"github.com/lahat-m/serv-kun/internal/pgguard"
	"github.com/lahat-m/serv-kun/internal/pgupgrade"
	"github.com/lahat-m/serv-kun/internal/standard"
	"github.com/lahat-m/serv-kun/internal/system"
	"github.com/spf13/cobra"
)

var springbootPostgresUpgradeCmd = &cobra.Command{
	Use:   "postgres-upgrade",
	Short: "Move the stack's Postgres to a new major version without losing its data",
	Long: `Upgrade the stack's database to a new PostgreSQL major version — 18 to 19,
say — carrying the data across.

A new major version can't read the old one's data files, so changing the
image tag on its own starts an empty database next to the old data (which
is why deploy, setup and update refuse to). This does the migration:

  1. Pulls the new image, and checks everything it can before stopping
     anything: the data it will read, where the new version will write, and
     that the compose file can be changed.
  2. Stops the stack, starts the old version on its data in a container of
     its own with no network, and dumps the database to
     /var/backups/serv-kun/. That file is also your backup.
  3. Changes the compose file's postgres image tags (with --to), recreates
     the database service on the new version, and restores the dump into it.
  4. Compares the row count of every table with the count before the dump,
     and only then brings the rest of the stack back.

The old data files are not touched. With the official image from 18 on they
sit beside the new ones on the same volume (/var/lib/postgresql/18 and
/var/lib/postgresql/19), so going back is a matter of the old image tag. If
the restore or the comparison fails, this puts the old version back on its
own and restarts the stack.

Only the database the compose file names (POSTGRES_DB, owned by
POSTGRES_USER) is migrated. A cluster holding other databases or roles is
refused rather than half-migrated.

The site is down from step 2 until the stack is back — usually under a
minute for a small database. After --to, commit the same image change in
the repository, or the next pull of the compose file reverts it (deploy
would then refuse to recreate the database rather than lose it).`,
	Example: `  sudo serv-kun springboot postgres-upgrade --to 19
  sudo serv-kun springboot postgres-upgrade              # the compose file already says 19`,
	Args: cobra.NoArgs,
	RunE: runPostgresUpgrade,
}

func init() {
	f := springbootPostgresUpgradeCmd.Flags()
	f.String("to", "", "major version to upgrade to, e.g. 19 (default: the one the compose file names)")
	f.String("from", "", "major version of the data to migrate, when the volume holds clusters of more than one")
	f.String("service", "", "the database's compose service (default: the one running the postgres server)")
	f.BoolP("yes", "y", false, "don't ask before taking the stack down")
	f.Bool("keep-volume", false, "leave the database on its volume, rather than moving it to "+standard.DataVolume+", the standard")
}

const (
	pgBackupDir      = "/var/backups/serv-kun"
	pgReadyTimeout   = 3 * time.Minute
	pgUpgradeHealthy = 3 * time.Minute
)

// pgSide is one end of the migration: the server that holds the data now, or
// the one that will.
type pgSide struct {
	image  string // what to run it from
	major  string
	pgdata string // data directory, inside the container
	mounts []pgupgrade.Mount
	// The mount pgdata is on, and pgdata's path inside it.
	dataMount pgupgrade.Mount
	dataRel   string
}

func runPostgresUpgrade(cmd *cobra.Command, _ []string) error {
	requireRoot(cmd)
	printBanner("springboot postgres-upgrade")

	proj, err := absProject(projectFromFlags(cmd))
	if err != nil {
		return err
	}
	toFlag, _ := cmd.Flags().GetString("to")
	fromFlag, _ := cmd.Flags().GetString("from")
	svcFlag, _ := cmd.Flags().GetString("service")
	yes, _ := cmd.Flags().GetBool("yes")
	for _, v := range []string{toFlag, fromFlag} {
		if v != "" {
			if _, err := strconv.Atoi(v); err != nil {
				return fmt.Errorf("%q is not a major version — give a number such as 19", v)
			}
		}
	}

	unlock, err := lockStack(proj, "springboot postgres-upgrade")
	defer unlock()
	if err != nil {
		return err
	}

	cfg, err := composeConfig(proj)
	if err != nil {
		return err
	}
	if err := stopLeftoverUpgrade(cfg.Name); err != nil {
		return err
	}
	svc, err := pickDatabaseService(cfg, svcFlag)
	if err != nil {
		return err
	}
	spec := cfg.Services[svc]
	user := envOr(spec, "POSTGRES_USER", "postgres")
	db := envOr(spec, "POSTGRES_DB", user)

	// ── Where the data goes ─────────────────────────────────────────────
	plannedRef := spec.Image
	plannedMajor := imageMajor(plannedRef)
	target := pgSide{image: plannedRef, major: plannedMajor, mounts: plannedMounts(cfg, svc)}
	editCompose := false
	if toFlag != "" && toFlag != plannedMajor {
		ref, err := pgupgrade.Retag(plannedRef, toFlag)
		if err != nil {
			return fmt.Errorf("%w — set the new image in %s yourself and run this again without --to", err, proj.File)
		}
		target.image, target.major, editCompose = ref, toFlag, true
	}
	if target.major == "" {
		return fmt.Errorf("can't tell which PostgreSQL version %s names — pass --to with the major version to move to", plannedRef)
	}

	var newCompose, oldCompose []byte
	composePath := filepath.Join(proj.Dir, proj.File)
	if editCompose {
		oldCompose, err = os.ReadFile(composePath)
		if err != nil {
			return err
		}
		out, n := pgupgrade.RewriteImages(string(oldCompose), plannedRef, target.image)
		if n == 0 {
			return fmt.Errorf("%s doesn't spell out %q on an image: line (an env variable, perhaps) — "+
				"set the image to %s there yourself and run this again without --to", proj.File, plannedRef, target.image)
		}
		newCompose = []byte(out)
	}

	fmt.Printf("Pulling %s...\n", target.image)
	if err := runDocker("pull", target.image); err != nil {
		return fmt.Errorf("pull %s: %w — check the tag exists", target.image, err)
	}
	// PGDATA set on the service overrides the image's, in the container
	// compose will start — so it is where the new cluster has to be.
	pgdataFromCompose := envOr(spec, "PGDATA", "")
	if target.pgdata = pgdataFromCompose; target.pgdata == "" {
		target.pgdata = imageEnv(target.image, "PGDATA")
	}
	if target.pgdata == "" {
		return fmt.Errorf("%s sets no PGDATA, so where it keeps its data is unknown", target.image)
	}
	var ok bool
	if target.dataMount, target.dataRel, ok = pgupgrade.Locate(target.mounts, target.pgdata); !ok {
		return fmt.Errorf("%s keeps its data in %s, and the compose file mounts no volume there for %s — "+
			"it would live in the container and vanish with it. Mount the data volume at %s instead: images "+
			"before 18 mounted it at %s/data, 18 and later keep each version in a directory of its own under %s. "+
			"The same volume will do; the old data stays where it is",
			target.image, target.pgdata, svc, pgguard.DataRoot, pgguard.DataRoot, pgguard.DataRoot)
	}

	// ── The standard data volume ────────────────────────────────────────
	// A database on a volume of another name moves to the standard one on
	// the way: its data is dumped and loaded either way, and the old volume
	// is left as it is, for going back.
	volumeKey := dataVolumeKey(cfg, svc, target.dataMount.Target)
	renamedFrom := ""
	if keep, _ := cmd.Flags().GetBool("keep-volume"); !keep && !target.dataMount.Bind && volumeKey != "" && volumeKey != standard.DataVolume {
		why := volumeRenameBlocked(cfg, svc, volumeKey)
		if why == "" {
			if oldCompose == nil {
				if oldCompose, err = os.ReadFile(composePath); err != nil {
					return err
				}
			}
			text := string(oldCompose)
			if newCompose != nil {
				text = string(newCompose)
			}
			if out, err := pgupgrade.RenameDataVolume(text, volumeKey, standard.DataVolume); err != nil {
				why = fmt.Sprintf("%v in %s", err, proj.File)
			} else {
				newCompose = []byte(out)
				renamedFrom, volumeKey = volumeKey, standard.DataVolume
				name := cfg.Name + "_" + standard.DataVolume
				for i, m := range target.mounts {
					if m == target.dataMount {
						target.mounts[i].Source = name
					}
				}
				target.dataMount.Source = name
			}
		}
		if why != "" {
			fmt.Printf("! The database stays on the volume %s rather than moving to %s, the standard: %s\n",
				volumeKey, standard.DataVolume, why)
		}
	}

	// ── Where the data is ───────────────────────────────────────────────
	source, err := findSource(proj, cfg, svc, target, fromFlag)
	if err != nil {
		return err
	}
	if !pgupgrade.Older(source.major, target.major) {
		return fmt.Errorf("the data is PostgreSQL %s and the target is %s — this only moves to a newer major version",
			source.major, target.major)
	}
	if pgupgrade.SameDir(source.dataMount, source.dataRel, target.dataMount, target.dataRel) {
		if pgdataFromCompose != "" {
			return fmt.Errorf("the compose file sets PGDATA=%s on %s, so PostgreSQL %s would use the directory %s's data is in. "+
				"Point PGDATA at a directory of its own for the new version — %s/%s/docker, say, which is where the "+
				"image puts it when PGDATA isn't set — and run this again; the old data stays where it is",
				pgdataFromCompose, svc, target.major, source.major, pgguard.DataRoot, target.major)
		}
		return fmt.Errorf("PostgreSQL %s and %s would use the same directory (%s on %s), so the new version can't be set up "+
			"beside the old one. This is the layout of images before 18, with the volume mounted at %s/data. "+
			"Mount the volume at %s instead (the layout 18 and later use), and run this again",
			source.major, target.major, target.pgdata, describeMount(target.dataMount), pgguard.DataRoot, pgguard.DataRoot)
	}
	occupied, err := dirOccupied(target)
	if err != nil {
		return err
	}
	if occupied && target.dataRel == "" {
		// Moving the root of a mount aside would carry the cluster out of the
		// volume and into the container's own layer.
		return fmt.Errorf("%s already holds data, and it is the root of %s, so it can't be moved aside — "+
			"point the compose file at an empty volume for PostgreSQL %s", target.pgdata, describeMount(target.dataMount), target.major)
	}
	warnOldClients(cfg, svc, plannedRef, target)

	// ── Plan ────────────────────────────────────────────────────────────
	stamp := time.Now().Format("20060102-150405")
	dumpPath := filepath.Join(pgBackupDir, fmt.Sprintf("%s-%s-pg%s-%s.dump", cfg.Name, db, source.major, stamp))
	fmt.Printf("\nUpgrade %s from PostgreSQL %s to %s:\n", svc, source.major, target.major)
	fmt.Printf("  - data now:   %s on %s\n", source.pgdata, describeMount(source.dataMount))
	fmt.Printf("  - data next:  %s on %s\n", target.pgdata, describeMount(target.dataMount))
	fmt.Printf("  - database:   %s, owned by %s\n", db, user)
	fmt.Printf("  - dump:       %s\n", dumpPath)
	if editCompose {
		fmt.Printf("  - %s: %s → %s\n", proj.File, plannedRef, target.image)
	}
	if renamedFrom != "" {
		fmt.Printf("  - %s: the volume %s → %s, the standard (%s is left as it is)\n",
			proj.File, renamedFrom, standard.DataVolume, source.dataMount.Source)
	}
	if occupied {
		fmt.Printf("  - %s already holds a PostgreSQL %s cluster — it is moved aside to %s, not deleted\n"+
			"    (anything written to it is not migrated: the data comes from %s)\n",
			target.pgdata, target.major, pgupgrade.AsideDir(target.pgdata, stamp), source.pgdata)
	}
	fmt.Println("\nThe old data files are left as they are. The site is down until the stack is back.")
	if !yes {
		proceed := false
		if err := survey.AskOne(&survey.Confirm{Message: "Take the stack down and upgrade?", Default: false}, &proceed); err != nil {
			return err
		}
		if !proceed {
			fmt.Println("\nNothing changed.")
			return nil
		}
	}

	u := &pgUpgrade{
		proj: proj, svc: svc, user: user, db: db, project: cfg.Name, stamp: stamp, fromRef: plannedRef,
		source: source, target: target, dumpPath: dumpPath,
		composePath: composePath, oldCompose: oldCompose, newCompose: newCompose,
		occupied: occupied, env: serviceEnv(spec), renamedFrom: renamedFrom, volumeKey: volumeKey,
	}
	return u.run()
}

// pgUpgrade is the part that runs with the stack down.
type pgUpgrade struct {
	proj           compose.Project
	svc, user, db  string
	project, stamp string
	fromRef        string            // the postgres image the compose file named
	env            map[string]string // the database service's environment
	source, target pgSide
	dumpPath       string
	composePath    string
	oldCompose     []byte
	newCompose     []byte
	occupied       bool
	// renamedFrom is the volume key the data moved off to standard.DataVolume,
	// "" when it stays on its volume; volumeKey is the new cluster's.
	renamedFrom, volumeKey string
	settings               []string // ALTER DATABASE/ROLE ... SET, not carried over
	// roles are the cluster's besides user, carried over by roleScript,
	// which is kept beside the dump as rolesPath.
	roles        []string
	roleScript   []byte
	rolesPath    string
	wasRunning   []string
	pinnedSource string
	before       pgupgrade.Counts
	movedAside   string
	// How far it got, for fail() to undo.
	builtTarget         bool
	composeWritten      bool
	databaseWasReplaced bool
}

func (u *pgUpgrade) run() error {
	defer holdSignals()()
	out, _ := u.proj.Stdout("ps", "--status", "running", "--services")
	u.wasRunning = strings.Fields(out)

	fmt.Println("\nStopping the stack...")
	if err := u.proj.Run("stop"); err != nil {
		return u.fail(fmt.Errorf("compose stop: %w", err))
	}

	if err := u.dump(); err != nil {
		return u.fail(err)
	}

	if u.occupied {
		u.movedAside = pgupgrade.AsideDir(u.target.pgdata, u.stamp)
		fmt.Printf("\nMoving the existing %s aside to %s...\n", u.target.pgdata, u.movedAside)
		if err := runInImage(u.target.image, u.target.mounts, `mv "$1" "$2"`, u.target.pgdata, u.movedAside); err != nil {
			u.movedAside = ""
			return u.fail(fmt.Errorf("move %s aside: %w", u.target.pgdata, err))
		}
	}

	if err := u.build(); err != nil {
		return u.fail(err)
	}

	if u.newCompose != nil {
		mode := system.ModeOrDefault(u.composePath, 0o644)
		if err := system.AtomicWriteFile(u.composePath, u.newCompose, mode); err != nil {
			return u.fail(fmt.Errorf("write %s: %w", u.proj.File, err))
		}
		u.composeWritten = true
		fmt.Printf("\n✓ %s now runs %s\n", u.proj.File, u.target.image)
	}

	if err := u.switchOver(); err != nil {
		return u.fail(err)
	}

	fmt.Println("\nBringing the stack back...")
	if err := u.proj.Run("up", "-d"); err != nil {
		return fmt.Errorf("the data is on PostgreSQL %s and checked, but compose up failed: %w — "+
			"fix that and run: %s", u.target.major, err, u.proj.CommandLine("up", "-d"))
	}
	u.checkHealth()
	u.summary()
	return nil
}

// holdSignals keeps a dropped SSH session (SIGHUP), a Ctrl-C or a broken
// output pipe from ending the process while the stack is down: killed
// between steps, nothing would roll back or bring the stack up again. A
// docker command the signal reaches still dies, and its step then fails and
// rolls back like any other. Call the returned function to stop holding.
func holdSignals() func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGPIPE)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-ch:
				if s != syscall.SIGPIPE {
					fmt.Printf("\n! %s — the upgrade finishes or rolls back first; stopping halfway would leave the site down\n", s)
				}
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}

// stopLeftoverUpgrade stops the containers an interrupted upgrade of project
// left running, gently: they are PostgreSQL servers on the stack's data.
func stopLeftoverUpgrade(project string) error {
	for _, name := range pgUpgradeContainers(project) {
		fmt.Printf("Stopping %s, left running by an upgrade that was interrupted...\n", name)
		if err := exec.Command("docker", "stop", "-t", "120", name).Run(); err != nil {
			return fmt.Errorf("stop %s: %w — stop it yourself before going on", name, err)
		}
	}
	return nil
}

// dump starts the old version on its data, checks the cluster is one this can
// migrate whole, and dumps it.
func (u *pgUpgrade) dump() error {
	if err := os.MkdirAll(pgBackupDir, 0o700); err != nil {
		return err
	}
	u.pinnedSource = fmt.Sprintf("serv-kun-pgupgrade/%s:pg%s", u.project, u.source.major)
	if err := runDocker("tag", u.source.image, u.pinnedSource); err != nil {
		return fmt.Errorf("tag %s: %w", u.source.image, err)
	}

	name := "serv-kun-pgupgrade-" + u.project
	_ = exec.Command("docker", "rm", "-f", name).Run()
	args := []string{"run", "-d", "--name", name, "--network", "none",
		"--label", pgUpgradeLabel, "--label", pgUpgradeProjectLabel + "=" + u.project,
		"-e", "PGDATA=" + u.source.pgdata}
	for _, m := range u.source.mounts {
		args = append(args, "-v", m.Arg())
	}
	args = append(args, u.pinnedSource)
	fmt.Printf("\nStarting PostgreSQL %s on its data, with no network...\n", u.source.major)
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("docker run %s: %w\n%s", u.pinnedSource, err, out)
	}
	defer func() {
		// SIGINT is the image's stop signal: a fast shutdown, with a clean
		// checkpoint, so the old cluster stays exactly as it was.
		_ = exec.Command("docker", "stop", "-t", "120", name).Run()
		_ = exec.Command("docker", "rm", name).Run()
	}()
	if err := waitPostgres(name, pgReadyTimeout); err != nil {
		return err
	}

	if err := u.checkCluster(name); err != nil {
		return err
	}

	fmt.Printf("Dumping %s to %s...\n", u.db, u.dumpPath)
	f, err := os.OpenFile(u.dumpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	c := exec.Command("docker", "exec", name, "pg_dump", "-U", u.user, "-d", u.db, "-Fc")
	c.Stdout, c.Stderr = f, &stderr
	err = c.Run()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("pg_dump: %w\n%s", err, stderr.String())
	}
	if err := checkDumpHeader(u.dumpPath); err != nil {
		return err
	}
	if len(u.roles) > 0 {
		if u.roleScript, err = dumpRoles(name, u.user); err != nil {
			return err
		}
		u.rolesPath = strings.TrimSuffix(u.dumpPath, ".dump") + "-roles.sql"
		if err := writeNewFile(u.rolesPath, u.roleScript); err != nil {
			return err
		}
	}

	out, err := psql(name, u.user, u.db, pgupgrade.CountQuery)
	if err != nil {
		return fmt.Errorf("count rows: %w", err)
	}
	if u.before, err = pgupgrade.ParseCounts(out); err != nil {
		return err
	}
	fi, _ := os.Stat(u.dumpPath)
	fmt.Printf("✓ Dumped %d tables (%s)\n", len(u.before), humanBytes(fi.Size()))
	if len(u.roles) > 0 {
		fmt.Printf("✓ Dumped the roles besides %s: %s\n", u.user, strings.Join(u.roles, ", "))
	}
	return nil
}

// checkCluster refuses a cluster this would only half-migrate, and one there
// is no room to copy.
func (u *pgUpgrade) checkCluster(container string) error {
	settings, roles, err := checkOneDatabase(container, u.user, u.db)
	if err != nil {
		return err
	}
	u.roles = roles
	if len(settings) > 0 {
		u.settings = settings
		fmt.Println("! Settings made with ALTER DATABASE or ALTER ROLE ... SET are not carried over; set them again on the new version:")
		for _, s := range u.settings {
			fmt.Printf("    %s\n", s)
		}
	}

	out, err := psql(container, u.user, u.db, "SELECT pg_database_size(current_database())")
	if err != nil {
		return fmt.Errorf("database size: %w", err)
	}
	size, _ := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	need := uint64(size)*2 + 256<<20
	for _, p := range u.spacePaths() {
		if free, ok := freeBytes(p); ok && free < need {
			return fmt.Errorf("%s has %s free; the dump and the new copy of a %s database need about %s",
				p, humanBytes(int64(free)), humanBytes(size), humanBytes(int64(need)))
		}
	}
	return nil
}

// checkOneDatabase refuses a cluster that holds more than the database db
// carries: other databases, tables in the postgres database. It returns the
// cluster's roles besides user — such as one the app's migrations create for
// row-level security — which go along by dumpRoles, and the ALTER
// DATABASE/ROLE ... SET settings, which nothing carries.
func checkOneDatabase(container, user, db string) (settings, roles []string, err error) {
	out, err := psql(container, user, db, fmt.Sprintf(
		`SELECT datname FROM pg_database WHERE NOT datistemplate AND datname NOT IN ('postgres', %s) ORDER BY 1`, quoteLiteral(db)))
	if err != nil {
		return nil, nil, fmt.Errorf("inspect the cluster: %w", err)
	}
	if out != "" {
		return nil, nil, fmt.Errorf("the cluster holds more than database %s — also %s. This moves the one database "+
			"the compose file names; move the others by hand, or drop them, and run this again", db, strings.ReplaceAll(out, "\n", ", "))
	}
	out, err = psql(container, user, db, fmt.Sprintf(
		`SELECT rolname FROM pg_roles WHERE rolname !~ '^pg_' AND rolname <> %s ORDER BY 1`, quoteLiteral(user)))
	if err != nil {
		return nil, nil, fmt.Errorf("list the cluster's roles: %w", err)
	}
	if out != "" {
		roles = strings.Split(out, "\n")
	}

	// The postgres database is there in every cluster and is not moved —
	// fine while it is empty, as it is unless someone put tables in it.
	if db != "postgres" {
		out, err := psql(container, user, "postgres", userRelationsQuery)
		if err != nil {
			return nil, nil, fmt.Errorf("inspect the postgres database: %w", err)
		}
		if out != "" {
			return nil, nil, fmt.Errorf("the postgres database holds tables of its own (%s), and this moves only %s. "+
				"Move them into %s, or drop them, and run this again", strings.ReplaceAll(out, "\n", ", "), db, db)
		}
	}

	// ALTER DATABASE/ROLE ... SET lives outside any one database, so a dump
	// of one doesn't carry it. Rare, and quoting each kind of setting back
	// correctly is its own project — say what they were instead.
	out, err = psql(container, user, db, dbRoleSettingsQuery)
	if err != nil {
		return nil, nil, fmt.Errorf("read database and role settings: %w", err)
	}
	if out != "" {
		settings = strings.Split(out, "\n")
	}
	return settings, roles, nil
}

// dumpRoles is pg_dumpall --roles-only of the cluster in container: every
// role, with its attributes, password and memberships. Reading passwords
// takes a superuser, which the image makes of POSTGRES_USER.
func dumpRoles(container, user string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	c := exec.Command("docker", "exec", container, "pg_dumpall", "-U", user, "--roles-only")
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("pg_dumpall --roles-only: %w\n%s", err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// restoreRoles creates the roles of script, dumpRoles' output, in the
// cluster in container — all of them or, on an error, none — and leaves
// user, which the image made, as it is.
func restoreRoles(container, user, db string, script []byte) error {
	out, err := psql(container, user, db, "SELECT rolname FROM pg_roles")
	if err != nil {
		return fmt.Errorf("list the roles: %w", err)
	}
	existing := map[string]bool{}
	for _, r := range strings.Split(out, "\n") {
		existing[r] = true
	}
	var stderr bytes.Buffer
	c := exec.Command("docker", "exec", "-i", container, "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1",
		"--single-transaction", "-U", user, "-d", db)
	c.Stdin = strings.NewReader(pgupgrade.RoleScript(string(script), user, existing))
	c.Stdout, c.Stderr = io.Discard, &stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("create the roles: %w\n%s", err, stderr.String())
	}
	return nil
}

// restoreArgs are pg_restore's for loading a dump into db as user. With the
// roles carried over, objects keep their owners; without, the one role
// there is owns everything, as it did.
func restoreArgs(user, db string, rolesCarried bool) []string {
	args := []string{"pg_restore", "-U", user, "-d", db, "--exit-on-error", "--single-transaction"}
	if !rolesCarried {
		args = append(args, "--no-owner")
	}
	return args
}

// volumeRenameBlocked says why the data volume key can't move to the
// standard name, "" when it can.
func volumeRenameBlocked(cfg stackConfig, svc, key string) string {
	vol, ok := cfg.Volumes[key]
	if !ok || vol.External {
		return "the compose file doesn't declare it as a volume of its own"
	}
	if vol.Name != cfg.Name+"_"+key {
		return fmt.Sprintf("the compose file names it %s", vol.Name)
	}
	if _, ok := cfg.Volumes[standard.DataVolume]; ok {
		return fmt.Sprintf("the compose file declares a volume %s already", standard.DataVolume)
	}
	for _, name := range sortedServiceNames(cfg) {
		if name == svc {
			continue
		}
		for _, v := range cfg.Services[name].Volumes {
			if v.Type == "volume" && v.Source == key {
				return fmt.Sprintf("%s mounts it too", name)
			}
		}
	}
	return ""
}

// userRelationsQuery lists tables, views and sequences someone created, as
// opposed to the system's and those an extension brought.
const userRelationsQuery = `SELECT n.nspname || '.' || c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S') AND n.nspname <> 'information_schema' AND n.nspname !~ '^pg_'
AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
ORDER BY 1 LIMIT 10`

// dbRoleSettingsQuery lists ALTER DATABASE / ALTER ROLE ... SET settings.
const dbRoleSettingsQuery = `SELECT coalesce('role ' || r.rolname, 'every role') || ' in ' || coalesce('database ' || d.datname, 'every database') ||
': ' || array_to_string(s.setconfig, ', ')
FROM pg_db_role_setting s LEFT JOIN pg_roles r ON r.oid = s.setrole LEFT JOIN pg_database d ON d.oid = s.setdatabase ORDER BY 1`

// spacePaths are the filesystems the dump and the new cluster land on.
func (u *pgUpgrade) spacePaths() []string {
	paths := []string{pgBackupDir}
	if u.target.dataMount.Bind {
		paths = append(paths, u.target.dataMount.Source)
	} else if out, err := exec.Command("docker", "info", "--format", "{{.DockerRootDir}}").Output(); err == nil {
		paths = append(paths, strings.TrimSpace(string(out)))
	}
	return paths
}

// build creates the new version's cluster and restores the dump into it, in a
// container of its own with no network and the data volume mounted away from
// /var/lib/postgresql.
//
// Both are needed, not just tidy. On first start the 18+ image refuses to
// initialise if it sees a cluster anywhere under /var/lib/postgresql — 18/docker
// included — so the service itself can't create the new cluster beside the
// old one. And filling it here means the restore and its check are done
// before the service is touched: a failure leaves the stack as it was.
func (u *pgUpgrade) build() error {
	const mnt = "/serv-kun-pgdata"
	pgdata := path.Join(mnt, u.target.dataRel)

	envFile, err := os.CreateTemp("", "serv-kun-pg-env-*")
	if err != nil {
		return err
	}
	defer os.Remove(envFile.Name())
	for k, v := range u.env {
		if k == "PGDATA" || strings.ContainsAny(v, "\n\r") {
			continue
		}
		fmt.Fprintf(envFile, "%s=%s\n", k, v)
	}
	fmt.Fprintf(envFile, "PGDATA=%s\n", pgdata)
	if err := envFile.Close(); err != nil {
		return err
	}

	// A volume the compose file names but that doesn't exist yet — pgdata,
	// when the data moves there — is made the way compose would, or compose
	// warns from now on that it didn't make it.
	if m := u.target.dataMount; !m.Bind && u.volumeKey != "" && !volumeExists(m.Source) {
		if err := createComposeVolume(m.Source, u.project, u.volumeKey); err != nil {
			return err
		}
	}

	name := "serv-kun-pgupgrade-new-" + u.project
	_ = exec.Command("docker", "rm", "-f", "-v", name).Run()
	args := []string{"run", "-d", "--name", name, "--network", "none",
		"--label", pgUpgradeLabel, "--label", pgUpgradeProjectLabel + "=" + u.project,
		"--env-file", envFile.Name()}
	for _, m := range u.target.mounts {
		if m == u.target.dataMount {
			m.Target = mnt
		}
		args = append(args, "-v", m.Arg())
	}
	args = append(args, u.target.image)

	fmt.Printf("\nCreating the PostgreSQL %s cluster, with no network...\n", u.target.major)
	u.builtTarget = true
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("docker run %s: %w\n%s", u.target.image, err, out)
	}
	defer func() {
		_ = exec.Command("docker", "stop", "-t", "120", name).Run()
		// -v: the image declares /var/lib/postgresql a VOLUME, so this
		// container got an empty anonymous one there.
		_ = exec.Command("docker", "rm", "-v", name).Run()
	}()
	if err := waitPostgres(name, pgReadyTimeout); err != nil {
		return err
	}

	if len(u.roles) > 0 {
		fmt.Printf("Creating the roles %s...\n", strings.Join(u.roles, ", "))
		if err := restoreRoles(name, u.user, u.db, u.roleScript); err != nil {
			return err
		}
	}
	fmt.Printf("Restoring %s...\n", u.dumpPath)
	f, err := os.Open(u.dumpPath)
	if err != nil {
		return err
	}
	defer f.Close()
	var stderr bytes.Buffer
	c := exec.Command("docker", append([]string{"exec", "-i", name}, restoreArgs(u.user, u.db, len(u.roles) > 0)...)...)
	c.Stdin, c.Stdout, c.Stderr = f, io.Discard, &stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("pg_restore: %w\n%s", err, stderr.String())
	}

	out, err := psql(name, u.user, u.db, pgupgrade.CountQuery)
	if err != nil {
		return fmt.Errorf("count rows after restore: %w", err)
	}
	after, err := pgupgrade.ParseCounts(out)
	if err != nil {
		return err
	}
	if diff := pgupgrade.Diff(u.before, after); len(diff) > 0 {
		return fmt.Errorf("the restored database doesn't match the dump:\n    %s", strings.Join(diff, "\n    "))
	}
	// Planner statistics aren't in a dump; without them the first queries
	// on the new version plan blind.
	if _, err := psql(name, u.user, u.db, "ANALYZE"); err != nil {
		fmt.Printf("! ANALYZE failed (%v) — run it by hand; queries may be slow until autovacuum gets to it\n", err)
	}
	fmt.Printf("✓ Restored, and every table has the rows it had before (%d tables)\n", len(after))
	return nil
}

// switchOver recreates the database service on the new version, which finds
// the cluster build() made and starts on it.
func (u *pgUpgrade) switchOver() error {
	fmt.Printf("\nRecreating %s on PostgreSQL %s...\n", u.svc, u.target.major)
	u.databaseWasReplaced = true
	if err := u.proj.Run("up", "-d", "--no-deps", "--force-recreate", u.svc); err != nil {
		return fmt.Errorf("compose up %s: %w", u.svc, err)
	}
	cid, err := u.proj.ContainerID(u.svc)
	if err != nil {
		return err
	}
	if err := waitPostgres(cid, pgReadyTimeout); err != nil {
		return err
	}
	out, err := psql(cid, u.user, u.db, "SELECT current_setting('server_version_num')::int / 10000, current_setting('data_directory')")
	if err != nil {
		return fmt.Errorf("query %s: %w", u.svc, err)
	}
	if want := u.target.major + "|" + u.target.pgdata; out != want {
		return fmt.Errorf("%s came up as %q (major|data directory), expected %q", u.svc, out, want)
	}
	return nil
}

// fail puts the stack back the way it was, as far as the step that failed
// had got, and returns err with what happened.
func (u *pgUpgrade) fail(err error) error {
	fmt.Printf("\n✗ %s\n", err)
	var notes []string

	if u.composeWritten {
		if werr := system.AtomicWriteFile(u.composePath, u.oldCompose, system.ModeOrDefault(u.composePath, 0o644)); werr != nil {
			notes = append(notes, fmt.Sprintf("could not put %s back (%v) — set its postgres image to %s again by hand",
				u.proj.File, werr, u.fromRef))
		} else {
			notes = append(notes, fmt.Sprintf("%s is back as it was", u.proj.File))
		}
	}

	others := u.wasRunning
	switch {
	case u.databaseWasReplaced:
		// The new cluster is complete and was checked; it stays where it is
		// for a second try, and the service goes back to the old one.
		fmt.Printf("\nPutting PostgreSQL %s back on its data...\n", u.source.major)
		if rerr := u.rollbackDatabase(); rerr != nil {
			notes = append(notes, fmt.Sprintf("could not start PostgreSQL %s again: %v — its data is untouched at %s on %s",
				u.source.major, rerr, u.source.pgdata, describeMount(u.source.dataMount)))
			others = nil
		} else {
			notes = append(notes, fmt.Sprintf("%s runs PostgreSQL %s on its original data again", u.svc, u.source.major))
		}
		others = without(others, u.svc)
		notes = append(notes, fmt.Sprintf("the restored PostgreSQL %s cluster is left at %s", u.target.major, u.target.pgdata))
	case u.builtTarget:
		// Half-built by this run, from a directory that was empty or moved
		// aside first: nothing in it is anyone's data.
		if rerr := runInImage(u.target.image, u.target.mounts, `rm -rf "$1"`, u.target.pgdata); rerr != nil {
			notes = append(notes, fmt.Sprintf("could not remove the half-built %s (%v)", u.target.pgdata, rerr))
		}
	}

	if u.movedAside != "" && !u.databaseWasReplaced {
		if merr := runInImage(u.target.image, u.target.mounts, `[ ! -e "$2" ] && mv "$1" "$2"`, u.movedAside, u.target.pgdata); merr != nil {
			notes = append(notes, fmt.Sprintf("could not move %s back to %s (%v) — do it before starting %s",
				u.movedAside, u.target.pgdata, merr, u.svc))
			others = without(others, u.svc)
		} else {
			notes = append(notes, fmt.Sprintf("%s is back at %s", u.movedAside, u.target.pgdata))
			u.movedAside = ""
		}
	}

	if len(others) > 0 {
		fmt.Println("\nRestarting what was running...")
		if serr := u.proj.Run(append([]string{"start"}, others...)...); serr != nil {
			notes = append(notes, fmt.Sprintf("could not restart %s: %v", strings.Join(others, ", "), serr))
		}
	}

	fmt.Println()
	printRule()
	fmt.Println("Nothing was lost: the old data files were never written to.")
	for _, n := range notes {
		fmt.Printf("  - %s\n", n)
	}
	if _, serr := os.Stat(u.dumpPath); serr == nil {
		fmt.Printf("  - the dump is kept at %s\n", u.dumpPath)
	}
	if u.movedAside != "" {
		fmt.Printf("  - the cluster that was at %s is at %s\n", u.target.pgdata, u.movedAside)
	}
	printRule()
	return fmt.Errorf("postgres upgrade failed: %w", err)
}

// rollbackDatabase recreates the database service exactly as it ran before:
// the old image, pinned by the tag dump() gave it, with the old mounts.
func (u *pgUpgrade) rollbackDatabase() error {
	override, err := pgupgrade.RollbackOverride(u.svc, u.pinnedSource, u.source.mounts)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "serv-kun-pg-rollback-*.yml")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(override); err != nil {
		f.Close()
		return err
	}
	f.Close()

	c := exec.Command("docker", u.proj.ArgsWith([]string{f.Name()}, "up", "-d", "--no-deps", "--force-recreate", u.svc)...)
	c.Dir, c.Stdout, c.Stderr = u.proj.Dir, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		return err
	}
	cid, err := u.proj.ContainerID(u.svc)
	if err != nil {
		return err
	}
	return waitPostgres(cid, pgReadyTimeout)
}

func (u *pgUpgrade) checkHealth() {
	env, err := envfile.Read(filepath.Join(u.proj.Dir, u.proj.EnvFile))
	if err != nil || env["APP_DOMAIN"] == "" {
		return
	}
	url := "https://" + env["APP_DOMAIN"] + "/actuator/health"
	fmt.Printf("\nWaiting for %s to become healthy...\n", url)
	if err := healthcheck.WaitHealthy(url, pgUpgradeHealthy, 3*time.Second); err != nil {
		fmt.Printf("! %s\n", err)
		fmt.Println("  The data is migrated and checked; look at the app with: sudo serv-kun springboot logs")
		return
	}
	fmt.Println("✓ The app is healthy")
}

func (u *pgUpgrade) summary() {
	fmt.Println()
	printRule()
	fmt.Printf("✓ %s runs PostgreSQL %s, with every row it had on %s.\n", u.svc, u.target.major, u.source.major)
	fmt.Println()
	fmt.Printf("  Dump (also a backup):   %s\n", u.dumpPath)
	if u.rolesPath != "" {
		fmt.Printf("  Its roles:              %s\n", u.rolesPath)
	}
	fmt.Printf("  Old data, untouched:    %s on %s\n", u.source.pgdata, describeMount(u.source.dataMount))
	if u.movedAside != "" {
		fmt.Printf("  Cluster moved aside:    %s\n", u.movedAside)
	}
	fmt.Println()
	if len(u.settings) > 0 {
		fmt.Println("Not carried over — set again with ALTER DATABASE / ALTER ROLE ... SET:")
		for _, s := range u.settings {
			fmt.Printf("  %s\n", s)
		}
		fmt.Println()
	}
	if u.composeWritten {
		change := fmt.Sprintf("%s → %s on every postgres image", u.fromRef, u.target.image)
		if u.fromRef == u.target.image {
			change = ""
		}
		if u.renamedFrom != "" {
			change = strings.TrimPrefix(change+fmt.Sprintf(", and the volume %s → %s", u.renamedFrom, standard.DataVolume), ", and ")
		}
		fmt.Printf("Commit the same change to %s in the repository (%s),\n", u.proj.File, change)
		fmt.Println("or the next pull of the compose file puts the old one back.")
		fmt.Println()
	}
	fmt.Println("Going back: put the compose file's postgres service back as it was (image, and data mount if you")
	fmt.Println("changed it) and run")
	fmt.Printf("  %s\n", u.proj.CommandLine("up", "-d", "--force-recreate", u.svc))
	fmt.Println("Anything written since the upgrade stays behind on the new version.")
	fmt.Println()
	fmt.Println("Once you're sure, reclaim the space the old version holds:")
	cleanup := pgupgrade.CleanupFor(u.source.dataMount, u.source.dataRel, u.target.dataMount, u.target.dataRel)
	if u.renamedFrom != "" {
		cleanup = pgupgrade.CleanupVolume // nothing mounts the old volume any more
	}
	switch cleanup {
	case pgupgrade.CleanupVolume:
		fmt.Printf("  sudo docker volume rm %s\n", u.source.dataMount.Source)
	case pgupgrade.CleanupByHand:
		fmt.Printf("  the new cluster is inside the old one's directory (%s on %s), so no one-line delete\n",
			u.source.pgdata, describeMount(u.source.dataMount))
		fmt.Printf("  is safe: remove the old files by hand, leaving %s alone\n", u.target.dataRel)
	default:
		fmt.Printf("  sudo docker run --rm -v %s --entrypoint rm %s -rf %s\n",
			u.source.dataMount.Arg(), u.target.image, u.source.pgdata)
	}
	fmt.Printf("  sudo docker rmi %s\n", u.pinnedSource)
	printRule()
}

// ── Finding the source ─────────────────────────────────────────────────

// findSource works out which data to migrate: what the database container
// runs on when there is one, and otherwise the older cluster on the volume
// the compose file mounts — the state after `springboot clean` kept the
// volumes, or after a stack was taken down.
func findSource(proj compose.Project, cfg stackConfig, svc string, target pgSide, from string) (pgSide, error) {
	var mounts []pgupgrade.Mount
	if cid, err := proj.ContainerID(svc); err == nil {
		c, err := inspectContainer(cid)
		if err != nil {
			return pgSide{}, err
		}
		mounts = c.mounts
		major := pgguard.MajorFromEnv(c.env)
		if from == "" && major != "" && major != target.major {
			src := pgSide{image: c.imageID, major: major, pgdata: envIn(c.env, "PGDATA"), mounts: mounts}
			if src.pgdata == "" {
				return pgSide{}, fmt.Errorf("the %s container sets no PGDATA, so where its data is is unknown", svc)
			}
			var ok bool
			if src.dataMount, src.dataRel, ok = pgupgrade.Locate(mounts, src.pgdata); !ok {
				return pgSide{}, fmt.Errorf("the %s container keeps its data in %s, which is not on a volume — "+
					"it can't be reached once the container is replaced", svc, src.pgdata)
			}
			return src, nil
		}
	} else {
		mounts = plannedMounts(cfg, svc)
	}

	clusters, err := scanClusters(target.image, mounts)
	if err != nil {
		return pgSide{}, err
	}
	var candidates []pgupgrade.Cluster
	for _, c := range clusters {
		if (from != "" && c.Major == from) || (from == "" && pgupgrade.Older(c.Major, target.major)) {
			candidates = append(candidates, c)
		}
	}
	switch {
	case len(candidates) == 0 && from != "":
		return pgSide{}, fmt.Errorf("no PostgreSQL %s data on %s's volumes%s", from, svc, listClusters(clusters))
	case len(candidates) == 0:
		return pgSide{}, fmt.Errorf("%s already runs PostgreSQL %s and its volumes hold no older data to migrate%s",
			svc, target.major, listClusters(clusters))
	case len(candidates) > 1:
		return pgSide{}, fmt.Errorf("%s's volumes hold more than one older cluster%s — pick one with --from",
			svc, listClusters(clusters))
	}

	c := candidates[0]
	ref, err := pgupgrade.Retag(target.image, c.Major)
	if err != nil {
		return pgSide{}, fmt.Errorf("found PostgreSQL %s data at %s, but %v", c.Major, c.Dir, err)
	}
	fmt.Printf("Found PostgreSQL %s data at %s — pulling %s to read it...\n", c.Major, c.Dir, ref)
	if err := runDocker("pull", ref); err != nil {
		return pgSide{}, fmt.Errorf("pull %s: %w", ref, err)
	}
	src := pgSide{image: ref, major: c.Major, pgdata: c.Dir, mounts: mounts}
	src.dataMount, src.dataRel, _ = pgupgrade.Locate(mounts, c.Dir)
	return src, nil
}

func listClusters(cs []pgupgrade.Cluster) string {
	if len(cs) == 0 {
		return ""
	}
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = fmt.Sprintf("%s (%s)", c.Dir, c.Major)
	}
	return " — found: " + strings.Join(parts, ", ")
}

// scanClusters lists every PostgreSQL data directory on mounts. image is any
// image with a shell and find.
//
// A data directory is one with global/pg_control, not merely one with a
// PG_VERSION file: every database's directory under base/ has one of those
// too, and a pre-18 cluster at the root of a volume then reads as five.
func scanClusters(image string, mounts []pgupgrade.Mount) ([]pgupgrade.Cluster, error) {
	var targets []string
	var present []pgupgrade.Mount
	for _, m := range mounts {
		// docker run -v would create a missing volume; don't make one just
		// to look inside it.
		if !m.Bind && exec.Command("docker", "volume", "inspect", m.Source).Run() != nil {
			continue
		}
		present = append(present, m)
		targets = append(targets, m.Target)
	}
	if len(present) == 0 {
		return nil, nil
	}
	script := `for t in "$@"; do find "$t" -maxdepth 5 -path '*/global/pg_control' 2>/dev/null; done |
while read -r f; do d=$(dirname "$(dirname "$f")"); [ -f "$d/PG_VERSION" ] && echo "$d $(cat "$d/PG_VERSION")"; done; true`
	out, err := outputInImage(image, present, script, targets...)
	if err != nil {
		return nil, fmt.Errorf("look for data on the volumes: %w", err)
	}
	return pgupgrade.ParseClusters(out), nil
}

// dirOccupied reports whether the new version's data directory already holds
// something — typically an empty cluster a mistaken tag change initialised.
func dirOccupied(target pgSide) (bool, error) {
	m := target.dataMount
	if !m.Bind && exec.Command("docker", "volume", "inspect", m.Source).Run() != nil {
		return false, nil // compose creates it
	}
	out, err := outputInImage(target.image, []pgupgrade.Mount{m}, `[ -d "$1" ] && ls -A "$1" || true`, target.pgdata)
	if err != nil {
		return false, fmt.Errorf("look at %s: %w", target.pgdata, err)
	}
	return strings.TrimSpace(out) != "", nil
}

// ── Compose and docker helpers ─────────────────────────────────────────

// pickDatabaseService finds the service that runs the postgres server — the
// backup loop runs the same image but only pg_dump.
func pickDatabaseService(cfg stackConfig, want string) (string, error) {
	if want != "" {
		if _, ok := cfg.Services[want]; !ok {
			return "", fmt.Errorf("the compose file has no service %q", want)
		}
		return want, nil
	}
	var found []string
	for name, s := range cfg.Services {
		if !pgupgrade.IsPostgresImage(s.Image) {
			continue
		}
		if (s.Entrypoint == nil && s.Command == nil) || pgguard.RunsServer(s.Entrypoint, s.Command) {
			found = append(found, name)
		}
	}
	sort.Strings(found)
	switch len(found) {
	case 0:
		return "", errors.New("no service in the compose file runs the postgres image — name it with --service")
	case 1:
		return found[0], nil
	}
	return "", fmt.Errorf("more than one service runs a postgres server (%s) — pick one with --service", strings.Join(found, ", "))
}

// warnOldClients names other services on an older postgres image that the
// compose edit doesn't reach: pg_dump refuses a server newer than itself, so
// a backup loop left behind fails every night from now on.
func warnOldClients(cfg stackConfig, svc, plannedRef string, target pgSide) {
	for _, name := range sortedServiceNames(cfg) {
		s := cfg.Services[name]
		if name == svc || s.Image == plannedRef || !pgupgrade.IsPostgresImage(s.Image) {
			continue
		}
		if m := pgguard.MajorFromTag(s.Image); m != "" && pgupgrade.Older(m, target.major) {
			fmt.Printf("! %s runs %s. Its pg_dump is older than the server will be and will refuse to back it up —\n"+
				"  move it to %s too.\n", name, s.Image, target.image)
		}
	}
}

func sortedServiceNames(cfg stackConfig) []string {
	names := make([]string, 0, len(cfg.Services))
	for n := range cfg.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// plannedMounts lists the mounts the compose file gives svc, with volume keys
// resolved to their real names.
func plannedMounts(cfg stackConfig, svc string) []pgupgrade.Mount {
	var out []pgupgrade.Mount
	for _, v := range cfg.Services[svc].Volumes {
		switch v.Type {
		case "volume":
			if v.Source == "" {
				continue
			}
			name := v.Source
			if vol, ok := cfg.Volumes[v.Source]; ok && vol.Name != "" {
				name = vol.Name
			}
			out = append(out, pgupgrade.Mount{Source: name, Target: v.Target})
		case "bind":
			out = append(out, pgupgrade.Mount{Bind: true, Source: v.Source, Target: v.Target})
		}
	}
	return out
}

func serviceEnv(s stackService) map[string]string {
	env := map[string]string{}
	for k, v := range s.Environment {
		if v != nil {
			env[k] = *v
		}
	}
	return env
}

func envOr(s stackService, key, def string) string {
	if v, ok := s.Environment[key]; ok && v != nil && *v != "" {
		return *v
	}
	return def
}

type containerInfo struct {
	imageID string
	env     []string
	mounts  []pgupgrade.Mount
}

func inspectContainer(cid string) (containerInfo, error) {
	out, err := exec.Command("docker", "inspect", "--format", "{{json .}}", cid).Output()
	if err != nil {
		return containerInfo{}, fmt.Errorf("docker inspect %s: %w", cid, err)
	}
	var c struct {
		Image  string
		Config struct{ Env []string }
		Mounts []struct{ Type, Name, Source, Destination string }
	}
	if err := json.Unmarshal(out, &c); err != nil {
		return containerInfo{}, err
	}
	info := containerInfo{imageID: c.Image, env: c.Config.Env}
	for _, m := range c.Mounts {
		switch m.Type {
		case "volume":
			info.mounts = append(info.mounts, pgupgrade.Mount{Source: m.Name, Target: m.Destination})
		case "bind":
			info.mounts = append(info.mounts, pgupgrade.Mount{Bind: true, Source: m.Source, Target: m.Destination})
		}
	}
	return info, nil
}

func envIn(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

func imageEnv(ref, key string) string {
	out, err := exec.Command("docker", "image", "inspect", "--format", "{{json .Config.Env}}", ref).Output()
	if err != nil {
		return ""
	}
	var env []string
	if json.Unmarshal(out, &env) != nil {
		return ""
	}
	return envIn(env, key)
}

// imageMajor is the major version ref runs: PG_MAJOR when the image is local,
// its tag otherwise.
func imageMajor(ref string) string {
	if m := imageEnv(ref, "PG_MAJOR"); m != "" {
		return m
	}
	return pgguard.MajorFromTag(ref)
}

// outputInImage runs a shell script in a throwaway container of image with
// mounts and no network, and returns its stdout.
func outputInImage(image string, mounts []pgupgrade.Mount, script string, args ...string) (string, error) {
	cargs := []string{"run", "--rm", "--network", "none", "--entrypoint", "sh"}
	for _, m := range mounts {
		cargs = append(cargs, "-v", m.Arg())
	}
	cargs = append(cargs, image, "-c", script, "sh")
	cargs = append(cargs, args...)
	var stderr bytes.Buffer
	c := exec.Command("docker", cargs...)
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, stderr.String())
	}
	return string(out), nil
}

func runInImage(image string, mounts []pgupgrade.Mount, script string, args ...string) error {
	_, err := outputInImage(image, mounts, script, args...)
	return err
}

// waitPostgres waits until the server in container accepts TCP connections.
// TCP rather than the socket on purpose: during first-time initialisation the
// image runs a temporary server that listens on the socket only, then stops
// it — a restore that started against that one would be cut off midway.
func waitPostgres(container string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if out, err := exec.Command("docker", "inspect", "--format", "{{.State.Running}}", container).Output(); err == nil &&
			strings.TrimSpace(string(out)) == "false" {
			logs, _ := exec.Command("docker", "logs", "--tail", "30", container).CombinedOutput()
			return fmt.Errorf("PostgreSQL stopped while starting; its last log lines:\n%s", logs)
		}
		if exec.Command("docker", "exec", container, "pg_isready", "-q", "-h", "127.0.0.1").Run() == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("PostgreSQL in %s was not ready after %s", container, timeout)
		}
		time.Sleep(2 * time.Second)
	}
}

func psql(container, user, db, query string) (string, error) {
	var stderr bytes.Buffer
	c := exec.Command("docker", "exec", container, "psql", "-X", "-v", "ON_ERROR_STOP=1",
		"-U", user, "-d", db, "-At", "-F", "|", "-c", query)
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, stderr.String())
	}
	return strings.TrimSpace(string(out)), nil
}

// writeNewFile writes data to a new file at path that only root reads.
func writeNewFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func quoteLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// checkDumpHeader confirms the file is a custom-format dump, not an error
// message or an empty file that pg_dump's exit status somehow let through.
func checkDumpHeader(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 5)
	if _, err := io.ReadFull(f, head); err != nil || string(head) != "PGDMP" {
		return fmt.Errorf("%s is not a pg_dump archive — stopping before anything is replaced", path)
	}
	return nil
}

func freeBytes(path string) (uint64, bool) {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return 0, false
	}
	return st.Bavail * uint64(st.Bsize), true
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func describeMount(m pgupgrade.Mount) string {
	if m.Bind {
		return "the directory " + m.Source
	}
	return "volume " + m.Source
}

func without(list []string, drop string) []string {
	var out []string
	for _, s := range list {
		if s != drop {
			out = append(out, s)
		}
	}
	return out
}
