package cmd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	survey "github.com/AlecAivazis/survey/v2"
	"github.com/lahat-m/serv-kun/internal/deploykey"
	"github.com/lahat-m/serv-kun/internal/system"
	"github.com/spf13/cobra"
)

var repoCmd = &cobra.Command{
	Use:   "repo",
	Short: "Give this server read access to a GitHub repository",
	Args:  cobra.NoArgs,
	RunE:  showHelp,
}

var repoCloneCmd = &cobra.Command{
	Use:   "clone [owner/name] [directory]",
	Short: "Clone a GitHub repo through a read-only deploy key of its own",
	Long: `Clone a GitHub repository onto this server using a deploy key: an SSH key
that opens that one repository, read-only, and nothing else.

A server has no key GitHub knows, so a plain clone of a private repository
fails with "Permission denied (publickey)". This creates a key for the
repository, prints it with the page to add it on, waits while you do, checks
that GitHub accepts it, and clones.

Each repository gets its own key and its own ssh Host alias, because GitHub
refuses to attach one deploy key to a second repository. GitHub's host keys
are pinned rather than accepted on first use.

The key and the checkout belong to the user that will run ` + "`git pull`" + ` —
the deploy workflow scaffolded by ` + "`springboot init`" + ` pulls as its SSH
user, not as root.`,
	Example: `  sudo serv-kun repo clone
  sudo serv-kun repo clone lahat-m/kuniel
  sudo serv-kun repo clone git@github.com:lahat-m/kuniel.git /opt/kuniel`,
	Args: cobra.MaximumNArgs(2),
	RunE: runRepoClone,
}

func runRepoClone(cmd *cobra.Command, args []string) error {
	requireRoot(cmd)
	printBanner("serv-kun repo clone")

	repo, err := askRepo(args)
	if err != nil {
		return err
	}
	owner, err := askCheckoutOwner()
	if err != nil {
		return err
	}
	dir, err := askCheckoutDir(args, repo)
	if err != nil {
		return err
	}

	existing, err := inspectCheckoutDir(dir, repo)
	if err != nil {
		return err
	}

	if err := ensureGit(); err != nil {
		return err
	}
	for _, tool := range []string{"ssh", "ssh-keygen"} {
		if _, err := exec.LookPath(tool); err != nil {
			return fmt.Errorf("%s isn't installed — install openssh-client (apt) or openssh-clients (dnf) and re-run", tool)
		}
	}

	pubKey, err := prepareDeployKey(owner, repo)
	if err != nil {
		return err
	}

	if err := waitForGitHubAccess(owner, repo, pubKey); err != nil {
		return err
	}

	if existing != nil {
		if err := adoptCheckout(owner, repo, dir, existing); err != nil {
			return err
		}
	} else if err := cloneAs(owner, repo, dir); err != nil {
		return err
	}

	fmt.Println()
	printRule()
	fmt.Printf("%s is in %s, owned by %s.\n\n", repo.Slug(), dir, owner.Username)
	fmt.Printf("  Update it:   cd %s && git pull      (as %s, no sudo)\n", dir, owner.Username)
	fmt.Printf("  Next step:   cd %s && sudo serv-kun springboot setup\n", dir)
	fmt.Println()
	fmt.Println("For the deploy workflow, set these repository secrets on GitHub:")
	fmt.Printf("  HETZNER_APP_DIR    %s\n", dir)
	fmt.Printf("  HETZNER_SSH_USER   %s   (the workflow's `git pull` runs as this user)\n", owner.Username)
	printRule()
	return nil
}

func askRepo(args []string) (deploykey.Repo, error) {
	if len(args) > 0 {
		return deploykey.ParseRepo(args[0])
	}
	var answer string
	if err := survey.AskOne(&survey.Input{
		Message: "GitHub repository (owner/name or URL):",
		Help:    "e.g. lahat-m/kuniel, https://github.com/lahat-m/kuniel or git@github.com:lahat-m/kuniel.git",
	}, &answer, survey.WithValidator(func(ans interface{}) error {
		s, _ := ans.(string)
		_, err := deploykey.ParseRepo(s)
		return err
	})); err != nil {
		return deploykey.Repo{}, err
	}
	return deploykey.ParseRepo(answer)
}

func askCheckoutOwner() (*user.User, error) {
	def := os.Getenv("SUDO_USER")
	if def == "" {
		def = "root"
	}

	var name string
	if err := survey.AskOne(&survey.Input{
		Message: "Which user should own the checkout and run `git pull`?",
		Default: def,
		Help: "The deploy workflow runs `git pull` over SSH as HETZNER_SSH_USER, so use that account. " +
			"The deploy key is created in its ~/.ssh.",
	}, &name, survey.WithValidator(survey.Required)); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)

	u, err := user.Lookup(name)
	if err != nil {
		return nil, fmt.Errorf("no user %q on this server — create one with: sudo serv-kun user", name)
	}
	if u.Uid == "0" {
		fmt.Println("\n⚠ A root-owned checkout can't be updated by the deploy workflow: it runs")
		fmt.Println("  `git pull` as its SSH user, and that user can't write here or read root's key.")
		fmt.Println()
	}
	return u, nil
}

func askCheckoutDir(args []string, repo deploykey.Repo) (string, error) {
	if len(args) > 1 {
		return cleanCheckoutDir(args[1])
	}
	var dir string
	if err := survey.AskOne(&survey.Input{
		Message: "Clone into:",
		Default: "/opt/" + strings.ToLower(repo.Name),
	}, &dir, survey.WithValidator(func(ans interface{}) error {
		s, _ := ans.(string)
		_, err := cleanCheckoutDir(s)
		return err
	})); err != nil {
		return "", err
	}
	return cleanCheckoutDir(dir)
}

func cleanCheckoutDir(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !filepath.IsAbs(s) {
		return "", fmt.Errorf("%q isn't an absolute path — use something like /opt/myapp", s)
	}
	s = filepath.Clean(s)
	// /, /etc, /opt, /home…: a top-level directory is never where a single
	// repository was meant to land, and handing one to a deploy user is
	// worse than the clone failing.
	if filepath.Dir(s) == "/" {
		return "", fmt.Errorf("%s is a top-level directory — clone into one under it, e.g. /opt/myapp", s)
	}
	return s, nil
}

// checkout describes a directory that already holds this repository.
type checkout struct {
	origin string
	uid    int
}

// inspectCheckoutDir decides what to do with dir before anything is written:
// nil to clone into it, a checkout to adopt, or an error when it holds
// something else.
func inspectCheckoutDir(dir string, repo deploykey.Repo) (*checkout, error) {
	fi, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s exists and isn't a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}

	cfg, err := os.ReadFile(filepath.Join(dir, ".git", "config"))
	if err != nil {
		return nil, fmt.Errorf("%s isn't empty and isn't a git checkout — choose another directory", dir)
	}
	origin := deploykey.OriginURL(string(cfg))
	found, err := deploykey.ParseRepo(origin)
	if err != nil || !found.Same(repo) {
		what := origin
		if what == "" {
			what = "a repository with no origin"
		}
		return nil, fmt.Errorf("%s already holds %s, not %s — choose another directory", dir, what, repo.Slug())
	}

	uid := -1
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		uid = int(st.Uid)
	}
	fmt.Printf("%s is already a checkout of %s — setting up its key rather than cloning again.\n\n", dir, repo.Slug())
	return &checkout{origin: origin, uid: uid}, nil
}

func ensureGit() error {
	if _, err := exec.LookPath("git"); err == nil {
		return nil
	}
	var install bool
	if err := survey.AskOne(&survey.Confirm{
		Message: "git is not installed. Install it now?",
		Default: true,
	}, &install); err != nil {
		return err
	}
	if !install {
		return errors.New("git is required to clone")
	}
	osInfo, err := system.Detect()
	if err != nil {
		return err
	}
	switch osInfo.Family {
	case system.Debian:
		if err := system.RunCmd("apt-get", "update", "-qq"); err != nil {
			return fmt.Errorf("apt-get update: %w", err)
		}
		return system.RunCmd("apt-get", "install", "-y", "git")
	case system.RHEL:
		return system.RunCmd("dnf", "install", "-y", "git")
	}
	return errors.New("unsupported OS family")
}

// prepareDeployKey creates the repo's key if it doesn't exist yet, pins
// GitHub's host keys and writes the ssh Host alias, all in owner's ~/.ssh.
// It returns the public key.
func prepareDeployKey(owner *user.User, repo deploykey.Repo) (string, error) {
	sshDir := filepath.Join(owner.HomeDir, ".ssh")
	if _, err := os.Stat(sshDir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			return "", err
		}
		if err := system.ChownTo(sshDir, owner); err != nil {
			return "", err
		}
	}

	keyPath := repo.KeyPath(sshDir)
	if _, err := os.Stat(keyPath); err == nil {
		// Reused, never regenerated: it may already be on GitHub, and a new
		// key would silently invalidate that.
		fmt.Printf("✓ Using the existing deploy key %s\n", keyPath)
	} else {
		host, _ := os.Hostname()
		comment := fmt.Sprintf("serv-kun deploy key for %s on %s", repo.Slug(), host)
		c, err := system.CommandAs(owner, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", keyPath)
		if err != nil {
			return "", err
		}
		if out, err := c.CombinedOutput(); err != nil {
			return "", fmt.Errorf("ssh-keygen: %v: %s", err, strings.TrimSpace(string(out)))
		}
		fmt.Printf("✓ Created deploy key %s\n", keyPath)
	}

	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		// The private half is the one that matters; the public half can be
		// recomputed from it.
		c, cerr := system.CommandAs(owner, "ssh-keygen", "-y", "-f", keyPath)
		if cerr != nil {
			return "", cerr
		}
		if pub, err = c.Output(); err != nil {
			return "", fmt.Errorf("couldn't read the public half of %s: %w", keyPath, err)
		}
	}

	knownHosts := filepath.Join(sshDir, deploykey.KnownHostsFile)
	if err := writeOwnedFile(knownHosts, []byte(deploykey.GitHubKnownHosts), 0o644, owner); err != nil {
		return "", err
	}

	configPath := filepath.Join(sshDir, "config")
	current, err := os.ReadFile(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	updated := deploykey.UpsertBlock(string(current), repo, deploykey.ConfigBlock(repo, keyPath, knownHosts))
	if updated != string(current) {
		if err := writeOwnedFile(configPath, []byte(updated), system.ModeOrDefault(configPath, 0o600), owner); err != nil {
			return "", err
		}
	}
	fmt.Printf("✓ %s routes Host %s through that key, with GitHub's host keys pinned\n", configPath, repo.Alias())

	return strings.TrimSpace(string(pub)), nil
}

// writeOwnedFile writes atomically and hands the result to owner: the write
// happens as root, and ssh rejects a config that its user doesn't own.
func writeOwnedFile(path string, data []byte, perm os.FileMode, owner *user.User) error {
	if err := system.AtomicWriteFile(path, data, perm); err != nil {
		return err
	}
	return system.ChownTo(path, owner)
}

// waitForGitHubAccess checks the key against GitHub, and while GitHub doesn't
// know it yet, shows it, says where it goes, and checks again when asked.
func waitForGitHubAccess(owner *user.User, repo deploykey.Repo, pubKey string) error {
	shown := false
	fmt.Println()
	for {
		status, who, out := testGitHubAccess(owner, repo)
		switch status {
		case deploykey.OK:
			fmt.Printf("✓ GitHub accepts the key as %s's deploy key\n", who)
			return nil

		case deploykey.AccountKey:
			fmt.Printf("⚠ GitHub accepts the key, but as the account %q rather than as a deploy key.\n", who)
			fmt.Println("  It works, and it reaches every repository that account can — not just this")
			fmt.Println("  one. Moving it to the repository's Deploy keys page limits it to this repo.")
			return nil

		case deploykey.HostKey:
			return errors.New("github.com presented a host key that doesn't match the ones GitHub publishes. " +
				"Either GitHub has rotated its keys (update serv-kun) or something is intercepting the " +
				"connection — nothing was cloned")

		case deploykey.WrongRepo:
			fmt.Printf("✗ That key is a deploy key for %s, not %s.\n", who, repo.Slug())
			fmt.Printf("  Remove it from %s's Deploy keys and add it to %s's instead.\n", who, repo.Slug())

		case deploykey.Network:
			fmt.Println("✗ Couldn't reach github.com on port 22:")
			fmt.Println("  " + strings.ReplaceAll(strings.TrimSpace(out), "\n", "\n  "))
			fmt.Println("  Check this server's DNS and that outbound SSH isn't blocked.")

		case deploykey.NotAdded:
			if !shown {
				showDeployKey(repo, pubKey)
				shown = true
			} else {
				fmt.Println("✗ GitHub doesn't recognise the key yet. Check that it went onto")
				fmt.Printf("  %s's Deploy keys page and was saved.\n", repo.Slug())
			}

		default:
			fmt.Println("✗ Unexpected answer from GitHub:")
			fmt.Println("  " + strings.ReplaceAll(strings.TrimSpace(out), "\n", "\n  "))
		}

		var again bool
		if err := survey.AskOne(&survey.Confirm{
			Message: "Check access again?",
			Default: true,
		}, &again); err != nil {
			return err
		}
		if !again {
			return fmt.Errorf("stopped before cloning. The key is kept, so re-running `serv-kun repo clone %s` picks up where this left off",
				repo.Slug())
		}
	}
}

func showDeployKey(repo deploykey.Repo, pubKey string) {
	fmt.Println("GitHub doesn't know this key yet. Add it as a deploy key:")
	fmt.Println()
	fmt.Printf("  1. Open %s\n", repo.AddKeyURL())
	fmt.Println("     (repository → Settings → Deploy keys → Add deploy key)")
	fmt.Println("  2. Title: anything that names this server")
	fmt.Println("  3. Key: paste this line")
	fmt.Println()
	printRule()
	fmt.Println(pubKey)
	printRule()
	fmt.Println()
	fmt.Println("  4. Leave \"Allow write access\" unticked — the server only ever pulls.")
	fmt.Println()
}

// testGitHubAccess asks GitHub who the deploy key is.
//
// It ignores ~/.ssh/config (-F /dev/null) and names every option itself.
// IdentityFile accumulates across matching Host blocks, so through the alias
// a user's `Host *` key would be offered too — and if that key is on a GitHub
// account, GitHub would greet the account and this check would report it as
// the deploy key's doing. Only the deploy key is offered here.
func testGitHubAccess(owner *user.User, repo deploykey.Repo) (deploykey.Status, string, string) {
	sshDir := filepath.Join(owner.HomeDir, ".ssh")
	c, err := system.CommandAs(owner, "ssh", "-T",
		"-F", "/dev/null",
		"-i", repo.KeyPath(sshDir),
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityAgent=none",
		"-o", "UserKnownHostsFile="+filepath.Join(sshDir, deploykey.KnownHostsFile),
		"-o", "StrictHostKeyChecking=yes",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=15",
		"git@github.com")
	if err != nil {
		return deploykey.Unknown, "", err.Error()
	}
	// GitHub exits 1 even on success (it offers no shell), so the error is
	// expected and the output is what gets read.
	out, _ := c.CombinedOutput()
	status, who := deploykey.Classify(repo, string(out))
	return status, who, string(out)
}

func cloneAs(owner *user.User, repo deploykey.Repo, dir string) error {
	created := false
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		created = true
	}
	if err := system.ChownTo(dir, owner); err != nil {
		return err
	}

	fmt.Printf("\nCloning %s into %s...\n", repo.Slug(), dir)
	c, err := system.CommandAs(owner, "git", "clone", "--", repo.CloneURL(), dir)
	if err != nil {
		return err
	}
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		if created {
			_ = os.Remove(dir) // only if still empty
		}
		return fmt.Errorf("git clone: %w", err)
	}
	fmt.Printf("✓ Cloned with origin %s\n", repo.CloneURL())
	return nil
}

// adoptCheckout points an existing checkout of the repo at the deploy key, so
// its next `git pull` uses it.
func adoptCheckout(owner *user.User, repo deploykey.Repo, dir string, co *checkout) error {
	if co.uid >= 0 && strconv.Itoa(co.uid) != owner.Uid {
		holder := strconv.Itoa(co.uid)
		if u, err := user.LookupId(holder); err == nil {
			holder = u.Username
		}
		fmt.Printf("\n⚠ %s is owned by %s, not %s, so `git pull` as %s will fail.\n", dir, holder, owner.Username, owner.Username)
		fmt.Println("  Hand it over, leaving certs/ and .env.prod with their current owners:")
		fmt.Printf("    %s\n", handOverCommand(owner.Username, dir))
		return nil
	}

	if co.origin == repo.CloneURL() {
		fmt.Printf("✓ origin already goes through the deploy key\n")
		return nil
	}

	fmt.Printf("\norigin is currently %s\n", co.origin)
	var switchOrigin bool
	if err := survey.AskOne(&survey.Confirm{
		Message: fmt.Sprintf("Point origin at %s so `git pull` uses the deploy key?", repo.CloneURL()),
		Default: true,
	}, &switchOrigin); err != nil {
		return err
	}
	if !switchOrigin {
		fmt.Println("origin left as it is. The key is set up; use it by cloning or pulling from:")
		fmt.Println("  " + repo.CloneURL())
		return nil
	}

	c, err := system.CommandAs(owner, "git", "-C", dir, "remote", "set-url", "origin", repo.CloneURL())
	if err != nil {
		return err
	}
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("git remote set-url: %v: %s", err, strings.TrimSpace(string(out)))
	}
	fmt.Printf("✓ origin now %s\n", repo.CloneURL())
	return nil
}

// handOverCommand gives dir to user without touching what a deployed stack
// needs owned by someone else: certs/ belongs to the app container's user, so
// the app can read its JWT signing key, and .env.prod is root's at 0600
// because it holds the database password. A plain `chown -R` takes both — the
// app then fails at its next restart on a key it can no longer open.
func handOverCommand(user, dir string) string {
	// The .env.prod* pattern is quoted so find matches it, not the shell.
	return fmt.Sprintf(`sudo find %s \( -path %s -o -path %s \) -prune -o -exec chown %s:%s {} +`,
		shellQuote(dir), shellQuote(filepath.Join(dir, "certs")),
		shellQuote(filepath.Join(dir, ".env.prod")+"*"), user, user)
}

// shellQuote quotes s for a POSIX shell when it needs it.
func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`*?[]{}()<>|&;#~!") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
