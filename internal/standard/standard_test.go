package standard

import (
	"fmt"
	"testing"
)

func TestNginxBehind(t *testing.T) {
	for image, want := range map[string]bool{
		"nginx:1.27-alpine":            true,
		"nginx:1.30-alpine":            true,
		"nginx:1.30.9":                 true,
		"nginx:stable-alpine":          true, // names no branch
		"nginx:alpine":                 true,
		"nginx":                        true,
		NginxImage:                     false,
		"nginx:1.31.11-alpine3.22":     false,
		"docker.io/library/nginx:1.31": false,
		"nginx:1.32-alpine":            false,
		"nginx:2.0":                    false,
		"postgres:19-alpine":           false, // not nginx
		"ghcr.io/x/nginx:1.20":         false,
	} {
		if got := NginxBehind(image); got != want {
			t.Errorf("NginxBehind(%q) = %v, want %v", image, got, want)
		}
	}
}

func TestNginxFor(t *testing.T) {
	for image, want := range map[string]string{
		"nginx:1.27-alpine": NginxImage,
		"nginx:stable":      "nginx:" + NginxVersion,
		"nginx":             NginxImage,
	} {
		if got := NginxFor(image); got != want {
			t.Errorf("NginxFor(%q) = %q, want %q", image, got, want)
		}
	}
}

func TestPostgresBehind(t *testing.T) {
	for major, want := range map[string]bool{"17": true, "18": true, "19": false, "20": false, "": false, "x": false} {
		if got := PostgresBehind(major); got != want {
			t.Errorf("PostgresBehind(%q) = %v, want %v", major, got, want)
		}
	}
}

func TestStandardImagesAgree(t *testing.T) {
	if PostgresImage != fmt.Sprintf("postgres:%d-alpine", PostgresMajor) {
		t.Errorf("PostgresImage %q and PostgresMajor %d disagree", PostgresImage, PostgresMajor)
	}
	if NginxBehind(NginxImage) {
		t.Errorf("NginxImage %q is behind NginxVersion %s", NginxImage, NginxVersion)
	}
}
