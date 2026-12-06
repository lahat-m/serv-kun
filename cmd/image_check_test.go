package cmd

import (
	"strings"
	"testing"
)

func TestCheckImageRefAccepts(t *testing.T) {
	for _, ref := range []string{
		"ghcr.io/lahat-m/mastfoundation:latest",
		"ghcr.io/lahat-m/mastfoundation",
		"ghcr.io/lahat-m/mast-foundation:sha-0123abc",
		"ghcr.io/lahat-m/kuniel@sha256:" + strings.Repeat("a", 64),
		"lahatm/kuniel:1.2.3",      // Docker Hub user image
		"docker.io/lahatm/kuniel",  // the same, spelled out
		"registry.example.com/app", // self-hosted, single path is legitimate
		"localhost:5000/app:dev",
		"123456789012.dkr.ecr.eu-central-1.amazonaws.com/team/app:Latest", // tags may have capitals
	} {
		if err := checkImageRef(ref); err != nil {
			t.Errorf("checkImageRef(%q) = %v, want nil", ref, err)
		}
	}
}

func TestCheckImageRefRejects(t *testing.T) {
	cases := map[string]string{
		"":                                   "required",
		"mast-foundation":                    "official Docker Hub",
		"mast-foundation:latest":             "official Docker Hub",
		"docker.io/mast-foundation":          "official Docker Hub",
		"ghcr.io/mastfoundation:latest":      "no owner",
		"ghcr.io/Lahat-M/MastFoundation":     "lowercase",
		"https://ghcr.io/lahat-m/app":        "https://",
		"ghcr.io/lahat-m/app:la test":        "spaces",
		"ghcr.io/lahat-m/app:-bad":           "tag",
		"ghcr.io/lahat-m/app@sha256:nothex!": "digest",
		"ghcr.io/lahat-m/-app":               "component",
	}
	for ref, want := range cases {
		err := checkImageRef(ref)
		if err == nil {
			t.Errorf("checkImageRef(%q) = nil, want an error mentioning %q", ref, want)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("checkImageRef(%q) = %q, want it to mention %q", ref, err, want)
		}
	}
}

// The bare-name error has to say what to type instead, not just that it's wrong.
func TestCheckImageRefBareNameSuggestsAFullPath(t *testing.T) {
	err := checkImageRef("mast-foundation")
	if err == nil || !strings.Contains(err.Error(), "ghcr.io/<owner>/mast-foundation:latest") {
		t.Errorf("got %v, want a suggestion of the full ghcr.io path", err)
	}
}

func TestValidateImageRefToleratesSurroundingSpace(t *testing.T) {
	if err := validateImageRef("  ghcr.io/lahat-m/app:latest \n"); err != nil {
		t.Errorf("validateImageRef with surrounding space = %v", err)
	}
}

func TestPullFailureHint(t *testing.T) {
	image := "ghcr.io/lahat-m/mastfoundation:latest"
	cases := []struct {
		out, want string
	}{
		// The failure from the field: private or missing.
		{"Error response from daemon: pull access denied for mast-foundation, repository does not exist or may require 'docker login'", "docker login ghcr.io"},
		{"Error response from daemon: Head \"https://ghcr.io/v2/lahat-m/mastfoundation/manifests/latest\": unauthorized", "read:packages"},
		{"Error response from daemon: manifest unknown", "build-and-push"},
		{"Error response from daemon: manifest for ghcr.io/lahat-m/mastfoundation:latest not found: manifest unknown", "build-and-push"},
		{"dial tcp: lookup ghcr.io: no such host", "DNS"},
		{"something unexpected", "output above"},
	}
	for _, c := range cases {
		if got := pullFailureHint(image, c.out); !strings.Contains(got, c.want) {
			t.Errorf("pullFailureHint(%q) = %q, want it to mention %q", c.out, got, c.want)
		}
	}

	// The login command names the image's own registry, not always ghcr.io.
	got := pullFailureHint("registry.example.com/team/app", "unauthorized")
	if !strings.Contains(got, "docker login registry.example.com") {
		t.Errorf("hint for a self-hosted registry = %q", got)
	}
}
