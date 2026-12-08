package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"

	"github.com/lahat-m/serv-kun/internal/compose"
	"github.com/lahat-m/serv-kun/internal/pgguard"
)

// guardPostgres returns the services among services that must not be
// recreated, each with the reasons — Postgres containers the compose file
// would move to a new major version or a different data volume, which starts
// them on an empty database. Services with no running container, or that
// hold no database, are never blocked.
func guardPostgres(proj compose.Project, cfg stackConfig, services []string) map[string][]string {
	blocked := map[string][]string{}
	for _, svc := range services {
		running, ok := runningPostgresState(proj, svc)
		if !ok || !running.HoldsData() {
			continue
		}
		if problems := pgguard.Problems(running, plannedPostgresState(cfg, svc)); len(problems) > 0 {
			blocked[svc] = problems
		}
	}
	return blocked
}

// runningPostgresState describes svc's current container, reporting false
// when it has none.
func runningPostgresState(proj compose.Project, svc string) (pgguard.State, bool) {
	cid, err := proj.ContainerID(svc)
	if err != nil {
		return pgguard.State{}, false
	}
	out, err := exec.Command("docker", "inspect", "--format", "{{json .}}", cid).Output()
	if err != nil {
		return pgguard.State{}, false
	}
	var c struct {
		Config struct {
			Image      string
			Env        []string
			Entrypoint []string
			Cmd        []string
		}
		Mounts []struct {
			Type, Name, Source, Destination string
		}
	}
	if json.Unmarshal(out, &c) != nil {
		return pgguard.State{}, false
	}

	mounts := map[string]string{}
	for _, m := range c.Mounts {
		switch m.Type {
		case "volume":
			mounts[m.Destination] = m.Name
		case "bind":
			mounts[m.Destination] = "bind:" + m.Source
		}
	}
	major := pgguard.MajorFromEnv(c.Config.Env)
	if major == "" {
		major = pgguard.MajorFromTag(c.Config.Image)
	}
	return pgguard.State{
		RunsServer: pgguard.RunsServer(c.Config.Entrypoint, c.Config.Cmd),
		Major:      major,
		Mounts:     mounts,
	}, true
}

// plannedPostgresState describes the container the compose file would start
// for svc. The major version comes from the image when it has been pulled,
// and from its tag otherwise.
func plannedPostgresState(cfg stackConfig, svc string) pgguard.State {
	s := cfg.Services[svc]
	mounts := map[string]string{}
	for _, v := range s.Volumes {
		switch v.Type {
		case "volume":
			if v.Source == "" {
				continue // anonymous: compose carries the existing one over
			}
			name := v.Source
			if vol, ok := cfg.Volumes[v.Source]; ok && vol.Name != "" {
				name = vol.Name
			}
			mounts[v.Target] = name
		case "bind":
			mounts[v.Target] = "bind:" + v.Source
		}
	}

	major := ""
	if out, err := exec.Command("docker", "image", "inspect", "--format", "{{json .Config.Env}}", s.Image).Output(); err == nil {
		var env []string
		if json.Unmarshal(out, &env) == nil {
			major = pgguard.MajorFromEnv(env)
		}
	}
	if major == "" {
		major = pgguard.MajorFromTag(s.Image)
	}
	return pgguard.State{Major: major, Mounts: mounts}
}

// reportPostgresGuard explains what was held back and what to do instead.
func reportPostgresGuard(blocked map[string][]string) {
	for _, svc := range sortedKeys(blocked) {
		fmt.Printf("\n✗ Not recreating %s — it would come back on an empty database:\n", svc)
		for _, p := range blocked[svc] {
			fmt.Printf("    • %s\n", p)
		}
		fmt.Printf("  %s keeps running as it is, on its current data.\n", svc)
	}
	fmt.Println()
	fmt.Println("  A new major version or data volume is a migration: dump the database,")
	fmt.Println("  switch, restore. For a new major version, put the compose file back to")
	fmt.Println("  what is running and let serv-kun do it:")
	fmt.Println("    sudo serv-kun springboot postgres-upgrade --to <major>")
	fmt.Println("  Other changes: https://github.com/lahat-m/serv-kun#upgrading-postgres-to-a-new-major-version")
	fmt.Println("  To stay where you are instead, put the compose file back to what is running.")
}

// requirePostgresUnchanged stops a command that is about to run `compose up`
// with dependencies — which recreates postgres along the way if its config
// changed — when that would orphan the database.
func requirePostgresUnchanged(proj compose.Project) error {
	cfg, err := composeConfig(proj)
	if err != nil {
		return nil // the command's own compose call will report this
	}
	names := make([]string, 0, len(cfg.Services))
	for svc := range cfg.Services {
		names = append(names, svc)
	}
	blocked := guardPostgres(proj, cfg, names)
	if len(blocked) == 0 {
		return nil
	}
	reportPostgresGuard(blocked)
	return errors.New("stopped before starting anything: " + strings.Join(sortedKeys(blocked), ", ") +
		" would have been recreated on an empty database")
}

func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
