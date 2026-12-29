package autoupdate

import (
	"strings"
	"testing"
	"time"

	"github.com/lahat-m/serv-kun/internal/standard"
)

// The Docker origin pattern has to match what Docker's repository actually
// declares in its Release file (Origin: Docker, Label: Docker CE), or Docker
// Engine is silently never updated — the gap this file exists to close.
func TestAptConfIncludesDockersRepository(t *testing.T) {
	conf := AptConf()
	if !strings.Contains(conf, `"origin=Docker,label=Docker CE";`) {
		t.Errorf("AptConf doesn't allow Docker's repository:\n%s", conf)
	}
	for _, want := range []string{
		`APT::Periodic::Unattended-Upgrade "1";`,
		`Unattended-Upgrade::Automatic-Reboot "true";`,
		`Unattended-Upgrade::Automatic-Reboot-Time "` + RebootTime + `";`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("AptConf missing %s", want)
		}
	}
}

// apt reads apt.conf.d in lexical order and the last scalar wins; the file
// has to sort after the distro's 20auto-upgrades and 50unattended-upgrades.
func TestAptConfSortsAfterTheDistroFiles(t *testing.T) {
	base := AptConfPath[strings.LastIndex(AptConfPath, "/")+1:]
	for _, distro := range []string{"20auto-upgrades", "50unattended-upgrades"} {
		if base <= distro {
			t.Errorf("%s sorts before %s, so the distro's settings would win", base, distro)
		}
	}
	// apt silently skips files in apt.conf.d whose names hold anything but
	// letters, digits, '-', '_' and '.' — the quietest failure possible.
	for _, r := range base {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			t.Errorf("%s contains %q, so apt would ignore it", base, r)
		}
	}
}

// Without the empty OnCalendar= the original schedule keeps firing too.
func TestTimerDropInClearsTheOriginalSchedule(t *testing.T) {
	d := TimerDropIn("04:00", "15m")
	clear := strings.Index(d, "OnCalendar=\n")
	set := strings.Index(d, "OnCalendar=*-*-* 04:00:00")
	if clear < 0 || set < 0 || clear > set {
		t.Errorf("drop-in must clear OnCalendar before setting it:\n%s", d)
	}
}

// The night's steps must not overlap: images, then packages, then reboot.
func TestTheNightIsOrdered(t *testing.T) {
	parse := func(s string) time.Time {
		v, err := time.Parse("15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	dur := func(s string) time.Duration {
		v, err := time.ParseDuration(s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	stackDone := parse(StackUpdateTime).Add(dur(StackUpdateSpread))
	hostStart := parse(HostUpgradeTime)
	hostDone := hostStart.Add(dur(HostUpgradeSpread))
	reboot := parse(RebootTime)
	if !stackDone.Before(hostStart) {
		t.Errorf("stack refresh can run until %s, into host upgrades at %s", stackDone.Format("15:04"), HostUpgradeTime)
	}
	if !hostDone.Before(reboot) {
		t.Errorf("host upgrades can start as late as %s, after the %s reboot", hostDone.Format("15:04"), RebootTime)
	}
}

func TestSetINI(t *testing.T) {
	conf := `[commands]
#  What kind of upgrade to perform:
upgrade_type = default
random_sleep = 0
# apply_updates = no

[emitters]
emit_via = stdio
`
	got := SetINI(conf, "commands", "upgrade_type", "security")
	got = SetINI(got, "commands", "apply_updates", "yes")
	got = SetINI(got, "base", "debuglevel", "1")

	if !strings.Contains(got, "upgrade_type = security") || strings.Contains(got, "upgrade_type = default") {
		t.Errorf("existing key not replaced:\n%s", got)
	}
	// A new key lands inside [commands], before [emitters].
	if i, j := strings.Index(got, "apply_updates = yes"), strings.Index(got, "[emitters]"); i < 0 || i > j {
		t.Errorf("new key not placed inside its section:\n%s", got)
	}
	if !strings.Contains(got, "# apply_updates = no") || !strings.Contains(got, "emit_via = stdio") {
		t.Errorf("unrelated lines changed:\n%s", got)
	}
	if !strings.HasSuffix(got, "[base]\ndebuglevel = 1\n") {
		t.Errorf("missing section not appended:\n%s", got)
	}
	if SetINI(got, "commands", "apply_updates", "yes") != got {
		t.Error("setting an unchanged value changed the file")
	}
}

// dnf picks security updates from advisory metadata, which Docker's
// repository doesn't publish — "security" would never update Docker Engine.
func TestDnfAutomaticCoversDocker(t *testing.T) {
	s := DnfAutomaticSettings()
	if s["upgrade_type"] != "default" || s["apply_updates"] != "yes" {
		t.Errorf("settings = %v", s)
	}
}

func TestStackUnits(t *testing.T) {
	if got := StackUnitName("mast-prod"); got != "serv-kun-update-mast-prod" {
		t.Errorf("StackUnitName = %q", got)
	}
	if got := StackUnitName("we ird/name"); got != "serv-kun-update-we-ird-name" {
		t.Errorf("StackUnitName = %q", got)
	}

	exec := SystemdQuote([]string{"/usr/local/bin/serv-kun", "springboot", "update", "--dir", "/opt/my app"})
	if exec != `/usr/local/bin/serv-kun springboot update --dir "/opt/my app"` {
		t.Errorf("SystemdQuote = %s", exec)
	}
	if got := SystemdQuote([]string{"50%"}); got != `"50%%"` {
		t.Errorf("SystemdQuote(%%) = %s — systemd expands %% specifiers", got)
	}

	service, timer := StackUnits("mast-prod", exec)
	if !strings.Contains(service, "Type=oneshot") || !strings.Contains(service, "ExecStart="+exec) {
		t.Errorf("service:\n%s", service)
	}
	for _, want := range []string{"OnCalendar=*-*-* " + StackUpdateTime + ":00", "Persistent=true", "WantedBy=timers.target"} {
		if !strings.Contains(timer, want) {
			t.Errorf("timer missing %s:\n%s", want, timer)
		}
	}
}

func TestStale(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	// nginx:1.27-alpine, last rebuilt when its branch closed.
	if !Stale(time.Date(2025, 4, 16, 0, 0, 0, 0, time.UTC), now) {
		t.Error("a 1.27-alpine image from April 2025 should be stale")
	}
	if Stale(now.AddDate(0, 0, -20), now) {
		t.Error("a 20-day-old image isn't stale")
	}
	if Stale(time.Time{}, now) {
		t.Error("an unknown build date isn't evidence of anything")
	}
}

func TestReplacement(t *testing.T) {
	cases := map[string]string{
		"nginx:1.27-alpine":             standard.NginxImage,
		"nginx:1.27":                    "nginx:" + standard.NginxVersion,
		"docker.io/library/nginx:1.25":  "nginx:" + standard.NginxVersion,
		"certbot/certbot:v2.11.0":       "certbot/certbot:latest",
		"postgres:15-alpine":            "", // a major bump is a migration, not a tag swap
		"ghcr.io/lahat-m/kuniel:latest": "",
	}
	for image, want := range cases {
		if got := Replacement(image); got != want {
			t.Errorf("Replacement(%q) = %q, want %q", image, got, want)
		}
	}
}
