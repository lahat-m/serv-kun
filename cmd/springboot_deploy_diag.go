package cmd

import (
	"fmt"
	"os/exec"
	"sort"
	"strings"

	"github.com/lahat-m/serv-kun/internal/compose"
)

// stoppedServices lists the services in the compose file, other than skip,
// that have no running container. It returns nil when compose can't be asked:
// deploy then falls back to touching the app alone, which is what it always
// did.
func stoppedServices(proj compose.Project, skip string) []string {
	cfg, err := composeConfig(proj)
	if err != nil {
		return nil
	}
	out, err := proj.Output("ps", "--status", "running", "--services")
	if err != nil {
		return nil
	}
	all := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		all = append(all, name)
	}
	return notRunning(all, strings.Fields(out), skip)
}

// notRunning is the part of stoppedServices that doesn't need docker.
func notRunning(all, running []string, skip string) []string {
	up := map[string]bool{}
	for _, s := range running {
		up[s] = true
	}
	var out []string
	for _, s := range all {
		if s != skip && !up[s] {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// printAppFailure says why the app is not healthy as directly as the logs
// allow. A plain tail is not enough: a Paketo-built image prints its Native
// Memory Tracking report on every exit — around a hundred lines — so the last
// 50 lines of a crash-looping app are that report and the next boot's banner,
// and the exception that killed it scrolls out of view.
func printAppFailure(proj compose.Project) {
	if cid, err := proj.ContainerID("app"); err == nil {
		out, err := exec.Command("docker", "inspect", "--format",
			"{{.State.Status}} {{.RestartCount}} {{.State.ExitCode}}", cid).Output()
		if err == nil {
			var status string
			var restarts, exit int
			if n, _ := fmt.Sscan(string(out), &status, &restarts, &exit); n == 3 && restarts > 0 {
				fmt.Printf("\nThe app container is crash-looping: %d restarts, last exit code %d.\n", restarts, exit)
			}
		}
	}

	logs, err := proj.Output("logs", "--no-color", "--no-log-prefix", "app")
	if err == nil {
		if cause := startupFailure(logs); len(cause) > 0 {
			fmt.Println("\nWhy the app stopped (most recent startup failure in its logs):")
			printRule()
			for _, line := range cause {
				fmt.Println(line)
			}
			printRule()
			fmt.Println("Full logs: sudo serv-kun springboot logs")
			return
		}
	}

	fmt.Println("\nLast 50 lines of app logs:")
	printRule()
	if err := proj.Run("logs", "--tail=50", "app"); err != nil {
		fmt.Printf("(could not fetch logs: %s)\n", err)
	}
	printRule()
}

const maxFailureLines = 30

// startupFailure picks the most recent Spring Boot startup failure out of the
// app's logs: from Spring's failure-analysis banner, or failing that the
// "Application run failed" line, or failing that the last line naming an
// exception — up to the first stack frame, which is where the message ends
// and the noise begins. Nil when none of those appear.
func startupFailure(logs string) []string {
	lines := strings.Split(strings.ReplaceAll(logs, "\r\n", "\n"), "\n")

	start := -1
	for _, marker := range []string{"APPLICATION FAILED TO START", "Application run failed", "Exception"} {
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.Contains(lines[i], marker) {
				start = i
				break
			}
		}
		if start >= 0 {
			// Keep the row of asterisks Spring draws above its banner.
			if marker == "APPLICATION FAILED TO START" && start > 0 && strings.HasPrefix(strings.TrimSpace(lines[start-1]), "***") {
				start--
			}
			break
		}
	}
	if start < 0 {
		return nil
	}

	var out []string
	for _, line := range lines[start:] {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "at ") || strings.HasPrefix(trimmed, "Native Memory Tracking:") {
			break
		}
		out = append(out, line)
		if len(out) == maxFailureLines {
			break
		}
	}
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	return out
}
