package cmd

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	survey "github.com/AlecAivazis/survey/v2"
	"github.com/lahat-m/serv-kun/internal/firewall"
	"github.com/lahat-m/serv-kun/internal/scaffold"
	"github.com/lahat-m/serv-kun/internal/sshd"
	"github.com/lahat-m/serv-kun/internal/sshkeys"
	"github.com/lahat-m/serv-kun/internal/system"
	"github.com/spf13/cobra"
)

const keyLoginWindow = 90 * 24 * time.Hour

var sshKeysCmd = &cobra.Command{
	Use:   "keys",
	Short: "List the SSH keys that can log in as a user, with when each last did",
	Long: `List the keys in a user's ~/.ssh/authorized_keys, each with the last time
it logged in and from where, read from sshd's log.

That is how to tell a lost machine's key from the one CI deploys with: CI's
logs in on every deploy, from GitHub's addresses.

Getting into a server whose only key was on a lost machine. Keys are named
after the server they open, kuniel here:

  MANUAL  On the new machine: ssh-keygen -t ed25519 -f ~/.ssh/kuniel -C "kuniel <machine>"
  MANUAL  Add ~/.ssh/kuniel.pub to your GitHub account (Settings > SSH and GPG keys).
  then either
          Run the repository's "Grant SSH access" workflow (Actions tab).
          It uses the deploy key, so no console is needed. Add it to an
          existing repository with 'serv-kun ssh keys workflow'.
  or
  MANUAL  Log in at the provider's web console (Hetzner: Servers > Console)
          and run:  sudo serv-kun ssh keys add --user <you> --github <name> --name kuniel
  then
  MANUAL  Log in from the new machine, and remove the lost one's key:
          sudo serv-kun ssh keys remove --user <you>`,
	Example: `  sudo serv-kun ssh keys --user deploy
  sudo serv-kun ssh keys add --user deploy --github lahat-m --name kuniel
  sudo serv-kun ssh keys add --user deploy --key "$(cat ~/.ssh/kuniel.pub)"   # the line, pasted
  sudo serv-kun ssh keys remove --user deploy
  serv-kun ssh keys workflow --dir ~/code/kuniel`,
	Args: cobra.NoArgs,
	RunE: runSSHKeysList,
}

var sshKeysAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Add public keys to a user's authorized_keys, from GitHub or pasted",
	Long: `Add public keys to a user's ~/.ssh/authorized_keys.

--github fetches https://github.com/<name>.keys — the short way in from a
provider's web console, where pasting a 100-character key is unreliable.
--key takes one key line; repeat it for more.

Each key is checked before anything is written: a key cut short or damaged
in a paste is refused rather than written where it can never log in. Keys
already there (by fingerprint) are skipped. ~/.ssh and the file get the
ownership and modes sshd insists on, which is the usual reason a hand-added
key silently doesn't work.`,
	Args: cobra.NoArgs,
	RunE: runSSHKeysAdd,
}

var sshKeysRemoveCmd = &cobra.Command{
	Use:   "remove [fingerprint...]",
	Short: "Remove keys from a user's authorized_keys — the lost machine's, say",
	Long: `Remove keys from a user's ~/.ssh/authorized_keys, by fingerprint, or chosen
from a list showing when each last logged in.

Refuses to remove the last key while sshd doesn't accept passwords: that
locks the account out of SSH, and only the provider's console gets back in.`,
	RunE: runSSHKeysRemove,
}

var sshKeysWorkflowCmd = &cobra.Command{
	Use:   "workflow",
	Short: "Write the \"Grant SSH access\" GitHub workflow into a repository",
	Long: `Write ` + scaffold.SSHAccessWorkflowPath + ` into a repository that deploys with
serv-kun, for projects created before 'springboot init' started generating
it. Run it where the repository is checked out — your workstation, not the
server — then commit and push it.

The workflow reaches the server with the deploy key the repository already
holds and adds a new machine's public key, so losing a workstation doesn't
need the provider's console.`,
	Args: cobra.NoArgs,
	RunE: runSSHKeysWorkflow,
}

func init() {
	for _, c := range []*cobra.Command{sshKeysCmd, sshKeysAddCmd, sshKeysRemoveCmd} {
		c.Flags().String("user", "", "the account whose keys these are (default: the user running sudo)")
	}
	sshKeysAddCmd.Flags().String("github", "", "add every public key on this GitHub account")
	sshKeysAddCmd.Flags().StringArray("key", nil, "a public key line to add (repeatable)")
	sshKeysRemoveCmd.Flags().BoolP("yes", "y", false, "don't ask before removing the keys named")
	sshKeysAddCmd.Flags().String("name", "", "the server's name, for the key file (~/.ssh/<name>) and ssh alias on the new machine (default: this host's name)")
	sshKeysWorkflowCmd.Flags().String("dir", ".", "the repository to write it into")
	sshKeysWorkflowCmd.Flags().String("name", "", "the server's name, for the key file (~/.ssh/<name>) and ssh alias (default: the repository's directory name)")
	sshKeysCmd.AddCommand(sshKeysAddCmd, sshKeysRemoveCmd, sshKeysWorkflowCmd)
}

// keysAccount is an account and its authorized_keys file.
type keysAccount struct {
	name     string
	uid, gid int
	home     string
	file     string
}

func resolveKeysAccount(cmd *cobra.Command) (keysAccount, error) {
	name, _ := cmd.Flags().GetString("user")
	if name == "" {
		// From a root console SUDO_USER is unset, and through `sudo -i` or
		// `sudo su` it can be root: neither says which account is meant.
		// root itself is fine when named — a server still logging in as
		// root, Hetzner's default, needs its keys managed too.
		if name = os.Getenv("SUDO_USER"); name == "root" {
			name = ""
		}
	}
	if name == "" {
		return keysAccount{}, errors.New("name the account with --user — from a root console there is no sudo user to default to")
	}
	u, err := user.Lookup(name)
	if err != nil {
		return keysAccount{}, fmt.Errorf("no account %q on this server", name)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return keysAccount{
		name: name, uid: uid, gid: gid, home: u.HomeDir,
		file: filepath.Join(u.HomeDir, ".ssh", "authorized_keys"),
	}, nil
}

func (a keysAccount) read() (string, error) {
	data, err := os.ReadFile(a.file)
	if os.IsNotExist(err) {
		return "", nil
	}
	return string(data), err
}

// write replaces authorized_keys atomically, with the ownership and modes
// sshd's StrictModes requires — it ignores a file it thinks others could
// have written, and says so only in its own log.
func (a keysAccount) write(content string) error {
	dir := filepath.Dir(a.file)
	// A symlinked ~/.ssh would have root write wherever it points.
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink — refusing to write through it", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chown(dir, a.uid, a.gid); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	if err := system.AtomicWriteFile(a.file, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Chown(a.file, a.uid, a.gid)
}

// ── list ───────────────────────────────────────────────────────────────

func runSSHKeysList(cmd *cobra.Command, _ []string) error {
	requireRoot(cmd)
	printBanner("ssh keys")
	acct, err := resolveKeysAccount(cmd)
	if err != nil {
		return err
	}
	content, err := acct.read()
	if err != nil {
		return err
	}
	keys, bad := sshkeys.ParseAll(content)
	printKeyTable(acct, keys, loginsFor(acct.name))
	for _, b := range bad {
		fmt.Printf("! not a usable key: %s\n", b)
	}
	if len(keys) > 0 {
		fmt.Printf("\nRemove one with: sudo serv-kun ssh keys remove --user %s\n", acct.name)
	}
	return nil
}

func loginsFor(name string) map[string]sshd.KeyLogin {
	logins, source, err := sshd.LastKeyLogins(name, keyLoginWindow)
	if err != nil {
		fmt.Printf("(last logins unknown: %v)\n\n", err)
		return nil
	}
	fmt.Printf("Last logins from %s, past %d days.\n\n", source, int(keyLoginWindow.Hours()/24))
	return logins
}

func printKeyTable(acct keysAccount, keys []sshkeys.Key, logins map[string]sshd.KeyLogin) {
	if len(keys) == 0 {
		fmt.Printf("No keys can log in as %s (%s).\n", acct.name, acct.file)
		return
	}
	fmt.Printf("Keys that can log in as %s (%s):\n\n", acct.name, acct.file)
	for i, k := range keys {
		fmt.Printf("  %d. %s\n", i+1, keyLine(k, logins))
		if k.Options != "" {
			fmt.Printf("       restricted: %s\n", k.Options)
		}
		if w := k.Weak(); w != "" {
			fmt.Printf("       ! %s\n", w)
		}
	}
}

func keyLine(k sshkeys.Key, logins map[string]sshd.KeyLogin) string {
	last := "no login in the logs"
	if l, ok := logins[k.Fingerprint]; ok {
		when := "at an unknown time"
		if !l.Time.IsZero() {
			when = l.Time.Local().Format("2006-01-02 15:04")
		}
		last = fmt.Sprintf("last login %s from %s", when, l.IP)
	}
	return fmt.Sprintf("%-28s %s  %s", k.Label(), k.Fingerprint, last)
}

// ── add ────────────────────────────────────────────────────────────────

func runSSHKeysAdd(cmd *cobra.Command, _ []string) error {
	requireRoot(cmd)
	printBanner("ssh keys add")
	acct, err := resolveKeysAccount(cmd)
	if err != nil {
		return err
	}
	name, err := keyName(cmd)
	if err != nil {
		return err
	}
	ghUser, _ := cmd.Flags().GetString("github")
	lines, _ := cmd.Flags().GetStringArray("key")
	if ghUser == "" && len(lines) == 0 {
		return errors.New("give --github <username> or --key \"<public key line>\"")
	}

	var keys []sshkeys.Key
	if ghUser != "" {
		fetched, err := fetchGitHubKeys(ghUser)
		if err != nil {
			return err
		}
		keys = append(keys, fetched...)
	}
	for _, line := range lines {
		if strings.Contains(line, "PRIVATE KEY") {
			return errors.New("that is a private key — give the .pub file's line instead, and treat the private key as exposed")
		}
		k, err := sshkeys.Parse(line)
		if err != nil {
			return fmt.Errorf("--key: %w", err)
		}
		keys = append(keys, k)
	}
	for _, k := range keys {
		if w := k.Weak(); w != "" {
			return fmt.Errorf("%s (%s): %s — make an ed25519 key instead", k.Label(), k.Fingerprint, w)
		}
	}

	content, err := acct.read()
	if err != nil {
		return err
	}
	merged, added := sshkeys.Merge(content, keys)
	if len(added) == 0 {
		fmt.Printf("All %d key(s) can already log in as %s — nothing to add.\n", len(keys), acct.name)
	} else {
		if err := acct.write(merged); err != nil {
			return fmt.Errorf("write %s: %w", acct.file, err)
		}
		fmt.Printf("✓ Added to %s:\n", acct.file)
		for _, k := range added {
			fmt.Printf("    %s  %s\n", k.Label(), k.Fingerprint)
		}
		if skipped := len(keys) - len(added); skipped > 0 {
			fmt.Printf("  (%d already there)\n", skipped)
		}
	}

	checkLoginPath(acct)

	printClientSetup(acct.name, name)
	return nil
}

// keyName is the server's name as the new machine knows it: the key file
// ~/.ssh/<name> and the ssh alias. --name, or this host's own name.
func keyName(cmd *cobra.Command) (string, error) {
	name, _ := cmd.Flags().GetString("name")
	if name == "" {
		host, err := os.Hostname()
		if err != nil {
			return "", errors.New("pass --name with the server's name, e.g. --name kuniel")
		}
		name, _, _ = strings.Cut(host, ".")
	}
	return name, scaffold.CheckServerName(name)
}

// printClientSetup prints what to do on the new machine — the part serv-kun,
// running on the server, can't do.
func printClientSetup(account, name string) {
	ip := publicIPv4()
	host := ip
	if host == "" {
		host = "<this server's IP>"
	}
	fmt.Printf("\nNext — MANUAL, on the new machine. Add to ~/.ssh/config:\n\n")
	fmt.Printf("    Host %s\n        HostName %s\n        User %s\n        IdentityFile ~/.ssh/%s\n        IdentitiesOnly yes\n\n",
		name, host, account, name)
	if ip == "" {
		fmt.Println("  (HostName: the server's IP, not a domain proxied through Cloudflare, which passes web traffic only)")
	}
	fmt.Printf("  then log in:  ssh %s\n", name)
	fmt.Printf("  The key is ~/.ssh/%s — if it isn't there yet:  ssh-keygen -t ed25519 -f ~/.ssh/%s -C \"%s <machine>\"\n",
		name, name, name)
	fmt.Println("\nThen — MANUAL, once logged in — remove the lost machine's key:")
	fmt.Printf("  sudo serv-kun ssh keys remove --user %s\n", account)
}

// publicIPv4 is this host's public IPv4 address, when one of its interfaces
// carries it (as on Hetzner Cloud), or "".
func publicIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipnet.IP.To4()
		if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() {
			continue
		}
		// 100.64.0.0/10, carrier-grade NAT: not reachable from outside.
		if ip[0] == 100 && ip[1]&0xc0 == 64 {
			continue
		}
		return ip.String()
	}
	return ""
}

func fetchGitHubKeys(name string) ([]sshkeys.Key, error) {
	url, err := sshkeys.GitHubKeysURL(name)
	if err != nil {
		return nil, err
	}
	fmt.Printf("Fetching %s...\n", url)
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w — does this server reach the internet?", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("GitHub has no account %q", name)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	keys, bad := sshkeys.ParseAll(string(body))
	for _, b := range bad {
		fmt.Printf("! skipped: %s\n", b)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("the GitHub account %q has no public SSH keys — MANUAL: add the new machine's "+
			"~/.ssh/<server>.pub under Settings > SSH and GPG keys, or pass its line with --key", name)
	}
	// GitHub serves the keys bare. A comment says where each came from, so a
	// later list doesn't show a row of unnamed keys.
	for i := range keys {
		if keys[i].Comment == "" {
			keys[i].Comment = "github.com/" + name
			keys[i].Line += " github.com/" + name
		}
	}
	return keys, nil
}

// checkLoginPath warns about what would stop the key that was just added from
// working anyway.
func checkLoginPath(acct keysAccount) {
	var warnings []string

	if settings, err := sshd.EffectiveSettings(); err == nil {
		if settings["pubkeyauthentication"] == "no" {
			warnings = append(warnings, "sshd has PubkeyAuthentication no — no key can log in")
		}
		if akf := settings["authorizedkeysfile"]; akf != "" && !strings.Contains(akf, ".ssh/authorized_keys") {
			warnings = append(warnings, fmt.Sprintf("sshd reads keys from %q, not ~/.ssh/authorized_keys", akf))
		}
		if acct.uid == 0 && settings["permitrootlogin"] == "no" {
			warnings = append(warnings, "sshd has PermitRootLogin no — root can't log in over SSH with any key; "+
				"add the key to an ordinary account with sudo instead")
		}
	}

	// StrictModes: sshd ignores the keys if the home directory is writable
	// by others.
	if fi, err := os.Stat(acct.home); err == nil && fi.Mode().Perm()&0o022 != 0 {
		warnings = append(warnings, fmt.Sprintf("%s is writable by group or others (%s) — sshd ignores the keys; "+
			"fix with: sudo chmod go-w %s", acct.home, fi.Mode().Perm(), acct.home))
	}

	port, _ := sshd.Port()
	if firewall.IsInstalled(firewall.UFW) {
		if status, err := firewall.Status(firewall.UFW); err == nil && strings.Contains(status, "Status: active") {
			sources, ok := sshkeys.SSHSources(status, port)
			if ok && !contains(sources, "Anywhere") {
				warnings = append(warnings, fmt.Sprintf(
					"the firewall lets SSH in only from %s. MANUAL: if the new machine is elsewhere, allow its address\n"+
						"      (curl ifconfig.me on it):  sudo ufw allow from <its IP> to any port %s proto tcp",
					strings.Join(sources, ", "), port))
			}
		}
	}

	for _, w := range warnings {
		fmt.Printf("\n! %s\n", w)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ── remove ─────────────────────────────────────────────────────────────

func runSSHKeysRemove(cmd *cobra.Command, args []string) error {
	requireRoot(cmd)
	printBanner("ssh keys remove")
	acct, err := resolveKeysAccount(cmd)
	if err != nil {
		return err
	}
	yes, _ := cmd.Flags().GetBool("yes")
	content, err := acct.read()
	if err != nil {
		return err
	}
	keys, _ := sshkeys.ParseAll(content)
	if len(keys) == 0 {
		return fmt.Errorf("%s has no keys to remove", acct.name)
	}
	logins := loginsFor(acct.name)

	chosen := args
	if len(chosen) == 0 {
		printKeyTable(acct, keys, logins)
		fmt.Println()
		options := make([]string, len(keys))
		for i, k := range keys {
			options[i] = keyLine(k, logins)
		}
		var picked []int
		if err := survey.AskOne(&survey.MultiSelect{
			Message: "Remove which keys? (space to select, enter to confirm)",
			Options: options,
		}, &picked); err != nil {
			return err
		}
		for _, i := range picked {
			chosen = append(chosen, keys[i].Fingerprint)
		}
		if len(chosen) == 0 {
			fmt.Println("Nothing removed.")
			return nil
		}
	}

	updated, removed := sshkeys.Remove(content, chosen)
	if len(removed) == 0 {
		return fmt.Errorf("none of %s is a key of %s — list them with: sudo serv-kun ssh keys --user %s",
			strings.Join(chosen, ", "), acct.name, acct.name)
	}
	if left, _ := sshkeys.ParseAll(updated); len(left) == 0 && !passwordLoginAllowed() {
		return fmt.Errorf("that removes every key of %s, and sshd doesn't accept passwords — nobody could log in as "+
			"%s over SSH again. Add the new key first", acct.name, acct.name)
	}

	fmt.Println("Removing:")
	for _, k := range removed {
		fmt.Printf("  - %s\n", keyLine(k, logins))
	}
	if !yes {
		if !isTerminal() {
			return errors.New("not asking without a terminal — pass --yes to remove the keys named")
		}
		ok := false
		if err := survey.AskOne(&survey.Confirm{Message: "Remove them?", Default: false}, &ok); err != nil {
			return err
		}
		if !ok {
			fmt.Println("Nothing removed.")
			return nil
		}
	}
	if err := acct.write(updated); err != nil {
		return fmt.Errorf("write %s: %w", acct.file, err)
	}
	fmt.Printf("✓ Removed %d key(s). Sessions already open stay open; new logins with them are refused.\n", len(removed))
	fmt.Println("  Keep this session open until a fresh login with a remaining key works.")
	return nil
}

func passwordLoginAllowed() bool {
	settings, err := sshd.EffectiveSettings()
	if err != nil {
		return true // unknown: don't block on a guess
	}
	return settings["passwordauthentication"] != "no"
}

func isTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// ── workflow ───────────────────────────────────────────────────────────

func runSSHKeysWorkflow(cmd *cobra.Command, _ []string) error {
	dir, _ := cmd.Flags().GetString("dir")
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return fmt.Errorf("%s is not a git repository's top directory — pass the repository with --dir", dir)
	}
	name, _ := cmd.Flags().GetString("name")
	if name == "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		name = filepath.Base(abs)
	}
	workflow, err := scaffold.SSHAccessWorkflowFor(name)
	if err != nil {
		return fmt.Errorf("%w — pass --name", err)
	}
	path := filepath.Join(dir, scaffold.SSHAccessWorkflowPath)
	if existing, err := os.ReadFile(path); err == nil {
		if string(existing) == workflow {
			fmt.Printf("%s is already up to date.\n", path)
			return nil
		}
		backup := path + ".bak." + time.Now().Format("20060102-150405")
		if err := os.Rename(path, backup); err != nil {
			return err
		}
		fmt.Printf("(the previous one is kept as %s)\n", backup)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(workflow), 0o644); err != nil {
		return err
	}
	fmt.Printf("✓ Wrote %s, for the server %q (key ~/.ssh/%s, alias 'ssh %s')\n\n", path, name, name, name)
	fmt.Println("MANUAL, to have it ready before you need it:")
	fmt.Printf("  1. Commit and push it:  git -C %s add %s && git -C %s commit -m \"Add SSH access workflow\" && git -C %s push\n",
		dir, scaffold.SSHAccessWorkflowPath, dir, dir)
	fmt.Println("  2. Nothing on the server: with serv-kun older than 1.5.6 there, it adds keys to the account")
	fmt.Println("     the deploy logs in as; with 1.5.6 or later and 'sudo serv-kun ci', to any account.")
	fmt.Println("\nWhen a machine is lost: Actions > Grant SSH access > Run workflow, with your GitHub username.")
	return nil
}
