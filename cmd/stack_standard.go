package cmd

import (
	"fmt"

	"github.com/lahat-m/serv-kun/internal/pgguard"
	"github.com/lahat-m/serv-kun/internal/standard"
)

// standardNotes says where the stack in cfg is behind serv-kun's standard —
// its PostgreSQL version and data volume, its nginx — and what moves it there.
func standardNotes(cfg stackConfig) []string {
	var notes []string
	if svc, err := pickDatabaseService(cfg, ""); err == nil {
		major := pgguard.MajorFromTag(cfg.Services[svc].Image)
		key := dataVolumeKey(cfg, svc, "")
		offVolume := key != "" && key != standard.DataVolume
		switch behind := standard.PostgresBehind(major); {
		case behind && offVolume:
			notes = append(notes, fmt.Sprintf("the database runs PostgreSQL %s on the volume %s; the standard is %d on %s. "+
				"%s moves it to both, data and all", major, key, standard.PostgresMajor, standard.DataVolume, standard.PostgresUpgrade()))
		case behind:
			notes = append(notes, fmt.Sprintf("the database runs PostgreSQL %s; the standard is %d. %s moves it, data and all",
				major, standard.PostgresMajor, standard.PostgresUpgrade()))
		case offVolume:
			notes = append(notes, fmt.Sprintf("the database is on the volume %s; the standard is %s, which the next "+
				"postgres-upgrade moves it to", key, standard.DataVolume))
		}
	}
	for _, name := range sortedServiceNames(cfg) {
		if img := cfg.Services[name].Image; standard.NginxBehind(img) {
			notes = append(notes, fmt.Sprintf("%s runs %s; the standard is %s. Change it in the compose file in the "+
				"repository, and the nightly update pulls it", name, img, standard.NginxFor(img)))
		}
	}
	return notes
}

func printStandardNotes(cfg stackConfig) {
	notes := standardNotes(cfg)
	if len(notes) == 0 {
		return
	}
	fmt.Println("\n! Behind serv-kun's standard:")
	for _, n := range notes {
		fmt.Printf("  - %s\n", n)
	}
}

// dataVolumeKey is the compose volume key svc mounts at target, or — with
// target "" — at the Postgres data directory, in either image layout. "" when
// it is a bind mount or nothing.
func dataVolumeKey(cfg stackConfig, svc, target string) string {
	for _, v := range cfg.Services[svc].Volumes {
		if v.Type != "volume" {
			continue
		}
		if v.Target == target || (target == "" && (v.Target == pgguard.DataRoot || v.Target == pgguard.DataRoot+"/data")) {
			return v.Source
		}
	}
	return ""
}
