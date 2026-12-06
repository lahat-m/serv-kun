package system

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"syscall"
)

// CommandAs builds a command that runs as u — its uid, gid and supplementary
// groups — from u's home directory, with an environment describing u rather
// than whoever invoked sudo.
//
// The environment is rebuilt rather than inherited. ssh and git look in $HOME
// for their config, so root's HOME would send them to /root/.ssh; and
// variables such as SSH_AUTH_SOCK or GIT_SSH_COMMAND, if anything carried
// them through sudo, would change which key gets offered.
func CommandAs(u *user.User, name string, args ...string) (*exec.Cmd, error) {
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("user %s has a non-numeric uid %q", u.Username, u.Uid)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("user %s has a non-numeric gid %q", u.Username, u.Gid)
	}

	var groups []uint32
	if ids, err := u.GroupIds(); err == nil {
		for _, id := range ids {
			if g, err := strconv.ParseUint(id, 10, 32); err == nil {
				groups = append(groups, uint32(g))
			}
		}
	}

	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: groups},
	}
	cmd.Dir = u.HomeDir
	cmd.Env = userEnv(u)
	return cmd, nil
}

func userEnv(u *user.User) []string {
	env := []string{
		"HOME=" + u.HomeDir,
		"USER=" + u.Username,
		"LOGNAME=" + u.Username,
	}
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if key == "PATH" || key == "TERM" || key == "LANG" || strings.HasPrefix(key, "LC_") {
			env = append(env, kv)
		}
	}
	return env
}

// ChownTo hands path to u. Files written by a root process are root's until
// told otherwise, and ssh refuses a config or key that its user doesn't own.
func ChownTo(path string, u *user.User) error {
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return fmt.Errorf("user %s has a non-numeric uid %q", u.Username, u.Uid)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return fmt.Errorf("user %s has a non-numeric gid %q", u.Username, u.Gid)
	}
	return os.Chown(path, uid, gid)
}
