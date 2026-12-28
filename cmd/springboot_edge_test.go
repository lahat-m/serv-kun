package cmd

import "testing"

func TestVersionAtLeast(t *testing.T) {
	for v, want := range map[string]bool{
		"2.24.4": true, "2.24.3": false, "2.29.1": true, "2.3.10": false,
		"5.8.1": true, "5.4.0-desktop.1": true, "1.29.2": false, "": false, "dev": false,
	} {
		if got := versionAtLeast(v, 2, 24, 4); got != want {
			t.Errorf("versionAtLeast(%q, 2.24.4) = %v, want %v", v, got, want)
		}
	}
}
