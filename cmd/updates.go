package cmd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	survey "github.com/AlecAivazis/survey/v2"
	"github.com/lahat-m/serv-kun/internal/autoupdate"
	"github.com/lahat-m/serv-kun/internal/system"
	"github.com/spf13/cobra"
)

var updatesCmd = &cobra.Command{
	Use:   "updates",
	Short: "Turn on automatic security updates for the host, Docker Engine included",
	Long: `Keep the host patched without logging in: package updates are applied every
night, Docker Engine's included, and the server reboots at ` + autoupdate.RebootTime + ` (server
time) on nights an update needs it.

On Debian/Ubuntu this configures unattended-upgrades; on the RHEL family,
dnf-automatic. Either way Docker's own repository is covered — the distros'
defaults leave it out, so Docker Engine is otherwise never updated.

This covers the host. The containers a springboot stack runs are refreshed
by ` + "`serv-kun springboot update --schedule`" + `.`,
	Args: cobra.NoArgs,
	RunE: runUpdates,
}

func runUpdates(cmd *cobra.Command, _ []string) error {
	requireRoot(cmd)
	printBanner("serv-kun updates")

	osInfo, err := system.Detect()
	if err != nil {
		return err
	}
	fmt.Printf("Detected OS: %s\n", osInfo.Pretty)
	fmt.Printf("Server time zone: %s — the times below are in it.\n\n", serverTimezone())

	fmt.Println("Every night:")
	fmt.Printf("  %s–%s  install updates (security fixes, Docker Engine included)\n",
		autoupdate.HostUpgradeTime, addSpread(autoupdate.HostUpgradeTime, autoupdate.HostUpgradeSpread))
	fmt.Printf("  %s        reboot, only if an update needs one; containers restart on their own\n", autoupdate.RebootTime)
	fmt.Println()

	var proceed bool
	if err := survey.AskOne(&survey.Confirm{
		Message: "Turn on automatic updates with these settings?",
		Default: true,
	}, &proceed); err != nil {
		return err
	}
	if !proceed {
		fmt.Println("Nothing changed.")
		return nil
	}
	fmt.Println()

	switch osInfo.Family {
	case system.Debian:
		err = enableUnattendedUpgrades()
	case system.RHEL:
		err = enableDnfAutomatic()
	default:
		err = errors.New("unsupported OS family")
	}
	if err != nil {
		return err
	}

	if _, err := os.Stat("/var/run/reboot-required"); err == nil {
		fmt.Println()
		fmt.Println("⚠ A reboot is already pending from an earlier update. It will happen at")
		fmt.Printf("  %s after the next nightly run, or now with:  sudo reboot\n", autoupdate.RebootTime)
	}
	return nil
}

func enableUnattendedUpgrades() error {
	if !dpkgInstalled("unattended-upgrades") {
		fmt.Println("Installing unattended-upgrades...")
		if err := system.RunCmd("apt-get", "update", "-qq"); err != nil {
			return fmt.Errorf("apt-get update: %w", err)
		}
		if err := system.RunCmd("apt-get", "install", "-y", "unattended-upgrades"); err != nil {
			return fmt.Errorf("install unattended-upgrades: %w", err)
		}
	}

	if err := system.AtomicWriteFile(autoupdate.AptConfPath, []byte(autoupdate.AptConf()), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", autoupdate.AptConfPath, err)
	}
	fmt.Printf("✓ %s written\n", autoupdate.AptConfPath)

	if err := writeTimerDropIn(autoupdate.AptUpgradeTimerDropIn); err != nil {
		return err
	}
	if err := enableTimers("apt-daily.timer", "apt-daily-upgrade.timer"); err != nil {
		return err
	}

	// Ask apt rather than trust the write: a file apt skips, or a later one
	// overriding it, would leave everything looking configured and nothing
	// updating.
	dump, err := exec.Command("apt-config", "dump").Output()
	if err != nil {
		return fmt.Errorf("apt-config dump: %w", err)
	}
	effective := string(dump)
	for _, want := range []struct{ text, what string }{
		{`APT::Periodic::Unattended-Upgrade "1";`, "daily upgrades"},
		{`origin=Docker,label=Docker CE`, "Docker's repository"},
		{`Unattended-Upgrade::Automatic-Reboot "true";`, "automatic reboots"},
	} {
		if !strings.Contains(effective, want.text) {
			return fmt.Errorf("apt doesn't report %s as enabled after writing %s — check `apt-config dump` "+
				"for a file in /etc/apt/apt.conf.d overriding it", want.what, autoupdate.AptConfPath)
		}
	}
	fmt.Println("✓ apt confirms: daily upgrades, Docker's repository, reboot when needed")

	if _, err := exec.LookPath("docker"); err == nil && !dockerFromDockerRepo() {
		fmt.Println("\n  Note: Docker here wasn't installed from Docker's repository (download.docker.com),")
		fmt.Println("  so it's updated with the distro's packages instead — still covered.")
	}

	printNextRun("apt-daily-upgrade.timer")
	fmt.Println("\nWhat ran, and when:  less /var/log/unattended-upgrades/unattended-upgrades.log")
	return nil
}

func dpkgInstalled(pkg string) bool {
	out, err := exec.Command("dpkg-query", "-W", "-f=${Status}", pkg).Output()
	return err == nil && strings.HasSuffix(strings.TrimSpace(string(out)), "installed")
}

// dockerFromDockerRepo reports whether apt knows Docker's repository.
func dockerFromDockerRepo() bool {
	matches, _ := filepath.Glob("/etc/apt/sources.list.d/*")
	for _, m := range matches {
		if b, err := os.ReadFile(m); err == nil && strings.Contains(string(b), "download.docker.com") {
			return true
		}
	}
	return false
}

func enableDnfAutomatic() error {
	// dnf5 (Fedora 41+) packages and names it differently.
	pkg, timer := "dnf-automatic", "dnf-automatic.timer"
	if out, err := exec.Command("dnf", "--version").CombinedOutput(); err == nil && strings.Contains(string(out), "dnf5") {
		pkg, timer = "dnf5-plugin-automatic", "dnf5-automatic.timer"
	}

	fmt.Printf("Installing %s...\n", pkg)
	if err := system.RunCmd("dnf", "install", "-y", pkg); err != nil {
		return fmt.Errorf("install %s: %w", pkg, err)
	}

	path := autoupdate.DnfAutomaticConfPath
	current, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	conf := string(current)
	settings := autoupdate.DnfAutomaticSettings()
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		conf = autoupdate.SetINI(conf, "commands", k, settings[k])
	}
	if conf != string(current) {
		if len(current) > 0 {
			backup := path + ".serv-kun.bak"
			if err := os.WriteFile(backup, current, 0o644); err != nil {
				return fmt.Errorf("back up %s: %w", path, err)
			}
			fmt.Printf("Backed up %s → %s\n", path, backup)
		}
		if err := system.AtomicWriteFile(path, []byte(conf), system.ModeOrDefault(path, 0o644)); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	fmt.Printf("✓ %s: apply all updates, reboot at %s when needed\n", path, autoupdate.RebootTime)

	if err := writeTimerDropIn("/etc/systemd/system/" + timer + ".d/serv-kun.conf"); err != nil {
		return err
	}
	if err := enableTimers(timer); err != nil {
		return err
	}
	printNextRun(timer)
	fmt.Printf("\nWhat ran, and when:  journalctl -u %s\n", strings.TrimSuffix(timer, ".timer")+".service")
	return nil
}

// writeTimerDropIn moves a package-update timer to HostUpgradeTime.
func writeTimerDropIn(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content := autoupdate.TimerDropIn(autoupdate.HostUpgradeTime, autoupdate.HostUpgradeSpread)
	if err := system.AtomicWriteFile(path, []byte(content), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	fmt.Printf("✓ %s written (updates run at %s)\n", path, autoupdate.HostUpgradeTime)
	return nil
}

func enableTimers(timers ...string) error {
	if err := system.RunCmd("systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	args := append([]string{"enable", "--now"}, timers...)
	if err := system.RunCmd("systemctl", args...); err != nil {
		return fmt.Errorf("enable %s: %w", strings.Join(timers, ", "), err)
	}
	return nil
}

func printNextRun(timer string) {
	out, err := exec.Command("systemctl", "show", timer, "-p", "NextElapseUSecRealtime", "--value").Output()
	if next := strings.TrimSpace(string(out)); err == nil && next != "" && next != "n/a" {
		fmt.Printf("✓ Next run: %s\n", next)
	}
}

// addSpread returns at plus spread as HH:MM, for display.
func addSpread(at, spread string) string {
	var h, m int
	if _, err := fmt.Sscanf(at, "%d:%d", &h, &m); err != nil {
		return at
	}
	var mins int
	if _, err := fmt.Sscanf(spread, "%dm", &mins); err != nil {
		return at
	}
	total := (h*60 + m + mins) % (24 * 60)
	return fmt.Sprintf("%02d:%02d", total/60, total%60)
}
