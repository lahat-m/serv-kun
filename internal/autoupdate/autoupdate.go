// Package autoupdate renders the configuration that keeps a server patched
// without anyone logging in: the host's own package updates, and a nightly
// refresh of a compose stack's images.
//
// The night is ordered so the steps don't trample each other (server time):
//
//	03:30–03:50  stack images pulled; containers whose image changed recreated
//	04:00–04:15  host packages upgraded (Docker Engine included)
//	04:30        reboot, only if an upgrade needs one
//
// A Docker Engine upgrade restarts every container, and a reboot restarts
// everything; doing both while traffic is lowest, and after the image refresh
// rather than during it, is the point of pinning these times.
package autoupdate

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	// StackUpdateTime is when the stack's image refresh runs.
	StackUpdateTime = "03:30"
	// StackUpdateSpread is the random delay added to it, so several servers
	// provisioned alike don't hit the registry in the same second.
	StackUpdateSpread = "20m"
	// HostUpgradeTime is when host package upgrades run.
	HostUpgradeTime = "04:00"
	// HostUpgradeSpread is the random delay added to it.
	HostUpgradeSpread = "15m"
	// RebootTime is when a reboot happens, on nights an upgrade asked for one.
	RebootTime = "04:30"
)

// ── Debian / Ubuntu: unattended-upgrades ─────────────────────────────────────

// AptConfPath is serv-kun's own apt configuration file. It sorts after the
// distro's 20auto-upgrades and 50unattended-upgrades, so its scalar settings
// win and its lists add to theirs — nothing the distro ships is edited, and
// deleting this one file undoes it.
const AptConfPath = "/etc/apt/apt.conf.d/52serv-kun-auto-upgrades"

// AptUpgradeTimerDropIn moves apt's daily upgrade run into the night. Left to
// its default (06:00 plus up to an hour) a Docker Engine upgrade restarts
// every container at the start of the working day.
const AptUpgradeTimerDropIn = "/etc/systemd/system/apt-daily-upgrade.timer.d/serv-kun.conf"

// AptConf is the content of AptConfPath.
func AptConf() string {
	return fmt.Sprintf(`// Written by serv-kun updates. Re-run it to rewrite this file; delete the
// file to go back to the distro's defaults.

// Download package lists and apply upgrades every day.
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
APT::Periodic::AutocleanInterval "7";

// The distro's defaults cover its own security updates — the kernel,
// OpenSSH, nginx from the distro. Docker Engine comes from Docker's own
// repository, which they don't include, so without this it is never updated.
Unattended-Upgrade::Origins-Pattern {
        "origin=Docker,label=Docker CE";
};

// Kernel and core-library patches only take effect after a reboot. Reboot,
// only when an upgrade asks for one, at a quiet hour — the containers come
// back on their own (restart: unless-stopped).
Unattended-Upgrade::Automatic-Reboot "true";
Unattended-Upgrade::Automatic-Reboot-Time "%s";

// Old kernels otherwise pile up in /boot until it fills and upgrades fail.
Unattended-Upgrade::Remove-Unused-Kernel-Packages "true";
`, RebootTime)
}

// TimerDropIn retimes a systemd timer to run daily at at, plus up to spread.
// The empty OnCalendar= is required: it clears the unit's own schedule, which
// would otherwise still fire alongside this one.
func TimerDropIn(at, spread string) string {
	return fmt.Sprintf(`# Written by serv-kun updates: run at night, before the %s reboot window.
[Timer]
OnCalendar=
OnCalendar=*-*-* %s:00
RandomizedDelaySec=%s
`, RebootTime, at, spread)
}

// ── RHEL family: dnf-automatic ───────────────────────────────────────────────

// DnfAutomaticConfPath is dnf-automatic's configuration (dnf4 and dnf5 alike).
const DnfAutomaticConfPath = "/etc/dnf/automatic.conf"

// DnfAutomaticSettings are the [commands] keys serv-kun sets.
//
// upgrade_type is "default" (every update), not "security". dnf decides what
// counts as a security update from the repository's advisory metadata, and
// Docker's repository publishes none — "security" would never update Docker
// Engine at all. RHEL-family updates are backports within a release, so
// taking all of them is the conservative choice it would be elsewhere.
func DnfAutomaticSettings() map[string]string {
	return map[string]string{
		"upgrade_type":     "default",
		"download_updates": "yes",
		"apply_updates":    "yes",
		"reboot":           "when-needed",
		"reboot_command":   fmt.Sprintf(`"shutdown -r %s 'Rebooting after applying package updates'"`, RebootTime),
	}
}

// SetINI returns content with key = value set in [section], replacing an
// existing assignment (commented-out ones are left alone and a live one
// added) or appending the section if it doesn't exist. Everything else is
// kept as written.
func SetINI(content, section, key, value string) string {
	lines := strings.Split(content, "\n")
	header := "[" + section + "]"
	start, end := -1, len(lines)
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			if start >= 0 {
				end = i
				break
			}
			if t == header {
				start = i
			}
		}
	}

	assignment := key + " = " + value
	if start < 0 {
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		if content != "" {
			content += "\n"
		}
		return content + header + "\n" + assignment + "\n"
	}

	for i := start + 1; i < end; i++ {
		k, _, ok := strings.Cut(lines[i], "=")
		if ok && strings.TrimSpace(k) == key {
			lines[i] = assignment
			return strings.Join(lines, "\n")
		}
	}

	// Insert after the section's last non-blank line, so it stays inside it.
	at := end
	for at > start+1 && strings.TrimSpace(lines[at-1]) == "" {
		at--
	}
	lines = append(lines[:at], append([]string{assignment}, lines[at:]...)...)
	return strings.Join(lines, "\n")
}

// ── the stack's images: a systemd timer ──────────────────────────────────────

var unitUnsafe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// StackUnitName is the systemd unit name (without suffix) for a compose
// project's nightly image refresh — one per project, so two stacks on one
// server each get their own.
func StackUnitName(project string) string {
	name := strings.Trim(unitUnsafe.ReplaceAllString(project, "-"), "-")
	if name == "" {
		name = "stack"
	}
	return "serv-kun-update-" + name
}

// StackUnits renders the oneshot service and its timer. execStart is the
// command line, already quoted for systemd.
func StackUnits(project, execStart string) (service, timer string) {
	service = fmt.Sprintf(`# Written by serv-kun springboot update --schedule.
[Unit]
Description=serv-kun: pull patched images for the %[1]s stack
Wants=network-online.target
After=network-online.target docker.service

[Service]
Type=oneshot
ExecStart=%[2]s
`, project, execStart)

	timer = fmt.Sprintf(`# Written by serv-kun springboot update --schedule.
[Unit]
Description=serv-kun: nightly image refresh for the %[1]s stack

[Timer]
OnCalendar=*-*-* %[2]s:00
RandomizedDelaySec=%[3]s
# Catch up after a night the server was off.
Persistent=true

[Install]
WantedBy=timers.target
`, project, StackUpdateTime, StackUpdateSpread)
	return service, timer
}

// SystemdQuote quotes args for an ExecStart= line.
func SystemdQuote(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		if a != "" && !strings.ContainsAny(a, " \t\"'\\$%;") {
			quoted[i] = a
			continue
		}
		r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `$$`, `%`, `%%`)
		quoted[i] = `"` + r.Replace(a) + `"`
	}
	return strings.Join(quoted, " ")
}

// ── stale images ─────────────────────────────────────────────────────────────

// StaleAfter is how old a freshly pulled image can be before its tag is
// suspected of no longer receiving updates. Maintained base images are
// rebuilt at least monthly for their OS packages alone; one that pulls fresh
// and is still half a year old is frozen.
const StaleAfter = 180 * 24 * time.Hour

// Stale reports whether an image built at created, just pulled, is from a
// tag that has stopped being updated.
func Stale(created, now time.Time) bool {
	return !created.IsZero() && now.Sub(created) > StaleAfter
}

// Replacement suggests a tag that keeps receiving patches for a stale image,
// or "" when there is no safe general answer. Postgres is deliberately absent:
// its major version decides the on-disk format, so moving to a newer major is
// a data migration, never a tag swap.
func Replacement(image string) string {
	name, _, _ := strings.Cut(image, "@")
	tag := ""
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name, tag = name[:i], name[i+1:]
	}
	switch strings.TrimPrefix(strings.TrimPrefix(name, "docker.io/"), "library/") {
	case "nginx":
		// stable is the branch nginx supports with fixes; a pinned minor
		// such as 1.27 stops being rebuilt once its branch closes.
		if strings.Contains(tag, "alpine") {
			return "nginx:stable-alpine"
		}
		return "nginx:stable"
	case "certbot/certbot":
		return "certbot/certbot:latest"
	}
	return ""
}
