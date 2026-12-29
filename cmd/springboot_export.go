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
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lahat-m/serv-kun/internal/bundle"
	"github.com/lahat-m/serv-kun/internal/compose"
	"github.com/lahat-m/serv-kun/internal/envfile"
	"github.com/lahat-m/serv-kun/internal/pgupgrade"
	"github.com/spf13/cobra"
)

var springbootExportCmd = &cobra.Command{
	Use:   "export",
	Short: "Pack what this stack has on the server into one file, to move it to another with import",
	Long: `Pack everything this stack has on this server that its repository doesn't
into one file, a bundle, for 'springboot import' to bring the stack up from on
another server:

  - the env file (.env.prod), and whatever the services mount from the
    project directory that git doesn't track — certs/, the app's JWT keys
  - a dump of the database
  - the volumes that hold more than the database: the TLS certificates, and
    any uploads. The database's own volume travels as the dump, and the
    nightly backups stay here.

The app is stopped first, so nothing it writes after the copy is left behind,
and it never runs on two servers at once. It stays stopped: the site is down
from here until DNS points at the new server. --keep-running leaves it up, for
a copy that is not a move.

The bundle holds the stack's secrets and its whole database, unencrypted. It is
written readable by root only; delete it once the move is done. --out - writes
it to standard output instead, to pipe it straight into import on the other
server without it being stored anywhere (see the example).`,
	Example: `  cd /opt/kuniel && sudo serv-kun springboot export
  sudo serv-kun springboot export --keep-running --out /root/kuniel.tar.gz

  # From your workstation, from the old server straight into the new one:
  ssh old-server sudo serv-kun springboot export --dir /opt/kuniel --out - |
    ssh new-server sudo serv-kun springboot import --dir /opt/kuniel --from -`,
	Args: cobra.NoArgs,
	RunE: runSpringbootExport,
}

func init() {
	f := springbootExportCmd.Flags()
	f.String("out", "", "where to write the bundle, or - for standard output (default: /var/backups/serv-kun/<project>-<time>.tar.gz)")
	f.Bool("keep-running", false, "leave the app running: for a copy, not a move")
	f.String("service", "", "the database service (default: the one running the postgres image)")
}

const exportDir = "/var/backups/serv-kun"

func runSpringbootExport(cmd *cobra.Command, _ []string) error {
	requireRoot(cmd)
	out, _ := cmd.Flags().GetString("out")
	keep, _ := cmd.Flags().GetBool("keep-running")
	want, _ := cmd.Flags().GetString("service")

	var toStdout *os.File
	if out == "-" {
		if fi, err := os.Stdout.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			return errors.New("--out - writes the bundle to standard output, which is a terminal here: pipe it into " +
				"'springboot import --from -' (see --help), or give a file")
		}
		// Standard output is the bundle: everything said from here goes to
		// stderr, the output of the commands this runs included.
		toStdout = os.Stdout
		os.Stdout = os.Stderr
		defer func() { os.Stdout = toStdout }()
		// A reader that goes away is a write error to clean up after, not a
		// signal that kills this with the dump left on disk.
		signal.Ignore(syscall.SIGPIPE)
	}
	printBanner("springboot export")

	proj, err := absProject(projectFromFlags(cmd))
	if err != nil {
		return err
	}
	unlock, err := lockStack(proj, "springboot export")
	defer unlock()
	if err != nil {
		return err
	}

	env, err := envfile.Read(filepath.Join(proj.Dir, proj.EnvFile))
	if err != nil {
		return fmt.Errorf("%w — export moves a stack that runs here", err)
	}
	cfg, err := composeConfig(proj)
	if err != nil {
		return err
	}
	svc, err := pickDatabaseService(cfg, want)
	if err != nil {
		return err
	}
	spec := cfg.Services[svc]
	user := envOr(spec, "POSTGRES_USER", "postgres")
	db := envOr(spec, "POSTGRES_DB", user)
	cid, err := proj.ContainerID(svc)
	if err != nil || !containerRunning(cid) {
		return fmt.Errorf("%s isn't running — start the stack (sudo serv-kun springboot deploy) and run this again", svc)
	}
	settings, roles, err := checkOneDatabase(cid, user, db)
	if err != nil {
		return err
	}
	verOut, err := psql(cid, user, db, "SHOW server_version_num")
	if err != nil {
		return fmt.Errorf("read the server's version: %w", err)
	}
	version, err := bundle.ParseVersionNum(verOut)
	if err != nil {
		return err
	}
	image, err := compose.ImageID(cid)
	if err != nil {
		return fmt.Errorf("the image %s runs: %w", svc, err)
	}

	roots := stackLocalFiles(proj, cfg)
	volumes := stackDataVolumes(cfg)

	tmp, err := os.MkdirTemp("/var/tmp", "serv-kun-export-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	stopCleanup := removeOnSignal(tmp, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stopCleanup()
	if sizeOut, err := psql(cid, user, db, "SELECT pg_database_size(current_database())"); err == nil {
		size, _ := strconv.ParseInt(sizeOut, 10, 64)
		if free, ok := freeBytes(tmp); ok && free < uint64(size)+256<<20 {
			return fmt.Errorf("%s has %s free, and the dump of a %s database needs about that much and more",
				filepath.Dir(tmp), humanBytes(int64(free)), humanBytes(size))
		}
	}

	// The roles first, while the site is still up: they change only with
	// a migration, which needs the app.
	rolesPath := ""
	if len(roles) > 0 {
		script, err := dumpRoles(cid, user)
		if err != nil {
			return err
		}
		rolesPath = filepath.Join(tmp, bundle.RolesEntry)
		if err := writeNewFile(rolesPath, script); err != nil {
			return err
		}
	}

	appStopped := false
	if _, ok := cfg.Services["app"]; ok && !keep {
		if len(runningServices(proj, []string{"app"})) > 0 {
			fmt.Println("Stopping the app, so nothing it writes after the copy is left behind...")
			if out, err := proj.Output("stop", "app"); err != nil {
				return fmt.Errorf("stop the app: %w\n%s", err, out)
			}
			fmt.Println("✓ App stopped — the site is down from here until it runs on the new server")
		}
		appStopped = true
	}
	stillStopped := func(err error) error {
		if !appStopped {
			return err
		}
		return fmt.Errorf("%w\nThe app is stopped. To start it again, in %s: %s", err, proj.Dir, proj.CommandLine("start", "app"))
	}

	fmt.Printf("\nDumping database %s...\n", db)
	dumpPath := filepath.Join(tmp, bundle.DatabaseEntry)
	if err := dumpDatabase(cid, user, db, dumpPath); err != nil {
		return stillStopped(err)
	}
	if fi, err := os.Stat(dumpPath); err == nil {
		fmt.Printf("✓ Dumped (%s)\n", humanBytes(fi.Size()))
	}

	if err := os.Mkdir(filepath.Join(tmp, "volumes"), 0o700); err != nil {
		return stillStopped(err)
	}
	for _, key := range volumes {
		name := cfg.Volumes[key].Name
		fmt.Printf("Copying volume %s...\n", name)
		if err := exportVolume(name, image, filepath.Join(tmp, filepath.FromSlash(bundle.VolumeEntry(key)))); err != nil {
			return stillStopped(err)
		}
	}

	filesPath := filepath.Join(tmp, bundle.FilesEntry)
	if err := writeFilesTar(filesPath, proj.Dir, roots); err != nil {
		return stillStopped(err)
	}

	host, _ := os.Hostname()
	m := bundle.Manifest{
		ID: bundle.NewID(), Created: time.Now().UTC(), ServKun: rootCmd.Version, Host: host,
		Project: cfg.Name, Dir: proj.Dir, Repo: gitRepo(proj.Dir), Domain: env["APP_DOMAIN"], EnvFile: proj.EnvFile,
		Files:      roots,
		Database:   &bundle.Database{Service: svc, User: user, Name: db, ServerVersionNum: version, Roles: roles},
		Volumes:    volumes,
		DBSettings: settings,
		AppStopped: appStopped,
	}

	var dest io.Writer = toStdout
	var outFile *os.File
	if toStdout == nil {
		if out == "" {
			out = filepath.Join(exportDir, fmt.Sprintf("%s-%s.tar.gz", cfg.Name, time.Now().Format("20060102-150405")))
		}
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return stillStopped(err)
		}
		outFile, err = os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return stillStopped(err)
		}
		dest = outFile
	}
	counted := &countingWriter{w: dest}
	fmt.Println("Writing the bundle...")
	err = writeBundle(counted, m, tmp, filesPath, dumpPath, rolesPath, volumes)
	if outFile != nil {
		if cerr := outFile.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(out)
		}
	}
	if err != nil {
		return stillStopped(fmt.Errorf("write the bundle: %w", err))
	}

	where := "standard output"
	if outFile != nil {
		where = out
	}
	fmt.Printf("\n✓ Exported %s to %s (%s):\n", cfg.Name, where, humanBytes(counted.n))
	fmt.Printf("  - files:    %s\n", strings.Join(roots, ", "))
	fmt.Printf("  - database: %s (PostgreSQL %d)\n", db, bundle.MajorOf(version))
	if len(roles) > 0 {
		fmt.Printf("  - roles:    %s, besides %s\n", strings.Join(roles, ", "), user)
	}
	if len(volumes) > 0 {
		fmt.Printf("  - volumes:  %s\n", strings.Join(volumes, ", "))
	}
	if len(settings) > 0 {
		fmt.Println("! Not carried over — settings made with ALTER DATABASE or ALTER ROLE ... SET; set them again on the new server:")
		for _, s := range settings {
			fmt.Printf("    %s\n", s)
		}
	}
	if outFile != nil {
		fmt.Println("\nIt holds the stack's secrets and its whole database, unencrypted: copy it to the new server")
		fmt.Println("(scp, as root), and delete it from both once the move is done. There, in a checkout of the")
		fmt.Println("repository (sudo serv-kun repo clone):")
		fmt.Printf("  sudo serv-kun springboot import --dir %s --from <the bundle>\n", proj.Dir)
	}
	if appStopped {
		fmt.Printf("\nThe app stays stopped here. If the move doesn't go ahead, start it again, in %s:\n  %s\n",
			proj.Dir, proj.CommandLine("start", "app"))
	}
	return nil
}

// stackLocalFiles is what the stack has in its directory that a clone of the
// repository doesn't: the env file, and what the services mount from the
// directory that git doesn't track — certs/, with the app's JWT keys.
// Relative to the directory, sorted, none inside another.
func stackLocalFiles(proj compose.Project, cfg stackConfig) []string {
	dir := realDir(proj.Dir)
	paths := []string{filepath.ToSlash(filepath.Clean(proj.EnvFile))}
	for _, name := range sortedServiceNames(cfg) {
		for _, v := range cfg.Services[name].Volumes {
			if v.Type != "bind" || v.Source == "" {
				continue
			}
			rel, err := filepath.Rel(dir, realDir(v.Source))
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, rel)); err != nil || gitTracks(proj.Dir, rel) {
				continue
			}
			paths = append(paths, filepath.ToSlash(rel))
		}
	}
	sort.Strings(paths)
	var out []string
	for _, p := range paths {
		if n := len(out); n > 0 && (p == out[n-1] || strings.HasPrefix(p, out[n-1]+"/")) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// stackDataVolumes are the compose volume keys worth carrying: every volume a
// service mounts, except those only the postgres image uses — the database's
// own, which travels as a dump, and the nightly backups of it.
func stackDataVolumes(cfg stackConfig) []string {
	users := map[string][]string{}
	for name, s := range cfg.Services {
		for _, v := range s.Volumes {
			if v.Type == "volume" && v.Source != "" {
				users[v.Source] = append(users[v.Source], name)
			}
		}
	}
	var keys []string
	for key, vol := range cfg.Volumes {
		if vol.External || len(users[key]) == 0 {
			continue
		}
		dbOnly := true
		for _, svc := range users[key] {
			if !pgupgrade.IsPostgresImage(cfg.Services[svc].Image) {
				dbOnly = false
			}
		}
		if !dbOnly {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// gitTracks reports whether git tracks rel, or anything under it, in the
// checkout at dir. Run as root in a checkout another user owns, git refuses
// the repository unless told it is safe.
func gitTracks(dir, rel string) bool {
	out, err := exec.Command("git", "-c", "safe.directory="+dir, "-C", dir, "ls-files", "--", rel).Output()
	return err == nil && strings.TrimSpace(string(out)) != ""
}

// gitRepo is owner/name of the checkout's origin, "" when it can't tell.
func gitRepo(dir string) string {
	out, err := exec.Command("git", "-c", "safe.directory="+dir, "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return bundle.RepoOf(string(out))
}

func dumpDatabase(container, user, db, dst string) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	c := exec.Command("docker", "exec", container, "pg_dump", "-U", user, "-d", db, "-Fc")
	c.Stdout, c.Stderr = f, &stderr
	err = c.Run()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("pg_dump: %w\n%s", err, stderr.String())
	}
	return checkDumpHeader(dst)
}

// exportVolume writes a tar of volume name's contents to dst, from a
// container of image with no network.
func exportVolume(name, image, dst string) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	c := exec.Command("docker", "run", "--rm", "--network", "none", "-v", name+":/v:ro",
		"--entrypoint", "tar", image, "-C", "/v", "-cf", "-", ".")
	c.Stdout, c.Stderr = f, &stderr
	err = c.Run()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("copy volume %s: %w\n%s", name, err, stderr.String())
	}
	return nil
}

func writeFilesTar(dst, dir string, roots []string) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = bundle.WriteFiles(f, dir, roots)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("pack %s: %w", strings.Join(roots, ", "), err)
	}
	return nil
}

func writeBundle(w io.Writer, m bundle.Manifest, tmp, filesPath, dumpPath, rolesPath string, volumes []string) error {
	bw := bundle.NewWriter(w)
	if err := bw.AddFile(bundle.FilesEntry, filesPath); err != nil {
		return err
	}
	if err := bw.AddFile(bundle.DatabaseEntry, dumpPath); err != nil {
		return err
	}
	if rolesPath != "" {
		if err := bw.AddFile(bundle.RolesEntry, rolesPath); err != nil {
			return err
		}
	}
	for _, key := range volumes {
		if err := bw.AddFile(bundle.VolumeEntry(key), filepath.Join(tmp, filepath.FromSlash(bundle.VolumeEntry(key)))); err != nil {
			return err
		}
	}
	return bw.Close(m)
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// removeOnSignal removes dir when one of sigs arrives, and exits, the way the
// deferred RemoveAll of a normal return would have: dir holds a database
// dump and the stack's secrets. Call the returned function when done.
func removeOnSignal(dir string, sigs ...os.Signal) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, sigs...)
	done := make(chan struct{})
	go func() {
		select {
		case s := <-ch:
			_ = os.RemoveAll(dir)
			fmt.Fprintf(os.Stderr, "\nStopped by %v.\n", s)
			os.Exit(1)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}
