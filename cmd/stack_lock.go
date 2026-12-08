package cmd

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/lahat-m/serv-kun/internal/compose"
	"github.com/lahat-m/serv-kun/internal/stacklock"
)

// stackLockWait is how long a command waits for another one on the same
// stack: long enough for a deploy queued behind another deploy, or behind a
// small database's upgrade.
const stackLockWait = 15 * time.Minute

// pgUpgradeLabel marks the containers postgres-upgrade runs PostgreSQL in;
// pgUpgradeProjectLabel says which stack's data they hold.
const (
	pgUpgradeLabel        = "serv-kun=postgres-upgrade"
	pgUpgradeProjectLabel = "serv-kun.project"
)

// lockStack keeps serv-kun commands that change the stack in proj from
// running on it at once, and refuses to touch a stack whose data a
// postgres-upgrade container still holds. Call the returned function when
// done; it is never nil.
func lockStack(proj compose.Project, what string) (func(), error) {
	l, err := stacklock.Acquire(proj.Dir, what, stackLockWait, func(holder string) {
		fmt.Printf("Waiting for another serv-kun command on this stack to finish: %s\n", holder)
	})
	if err != nil {
		var busy *stacklock.BusyError
		if errors.As(err, &busy) {
			return func() {}, fmt.Errorf("%w — still running after %s; try again once it has finished", err, stackLockWait)
		}
		return func() {}, err
	}
	if what != "springboot postgres-upgrade" {
		if err := refuseLeftoverUpgrade(proj); err != nil {
			l.Release()
			return func() {}, err
		}
	}
	return l.Release, nil
}

// refuseLeftoverUpgrade fails while a postgres-upgrade container of this
// stack is running: one the lock no longer covers because the upgrade that
// started it was killed. Starting the database service now would put a
// second server on its data.
func refuseLeftoverUpgrade(proj compose.Project) error {
	cfg, err := composeConfig(proj)
	if err != nil || cfg.Name == "" {
		return nil // the command reports a broken compose file itself
	}
	names := pgUpgradeContainers(cfg.Name)
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("%s still running on this stack's database files — left by a postgres-upgrade that was "+
		"interrupted. Starting the database now would put a second server on the same data. Run "+
		"'sudo serv-kun springboot postgres-upgrade' again, which stops it first, or stop it yourself: "+
		"sudo docker stop -t 120 %s", strings.Join(names, " and "), strings.Join(names, " "))
}

// pgUpgradeContainers lists the running postgres-upgrade containers of the
// compose project named project.
func pgUpgradeContainers(project string) []string {
	out, err := exec.Command("docker", "ps", "--format", "{{.Names}}",
		"--filter", "label="+pgUpgradeLabel,
		"--filter", "label="+pgUpgradeProjectLabel+"="+project).Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}
