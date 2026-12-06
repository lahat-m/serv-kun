package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/lahat-m/serv-kun/internal/compose"
)

// Docker's reference grammar, reduced to what an app image needs: an optional
// registry host (with a dot or a port, or "localhost"), lowercase path
// components, and an optional tag or digest.
var (
	imageComponentRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	imageHostRe      = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9.-]*[a-zA-Z0-9])?(?::[0-9]+)?$`)
	imageTagRe       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	imageDigestRe    = regexp.MustCompile(`^[a-z0-9]+(?:[+._-][a-z0-9]+)*:[a-fA-F0-9]{32,}$`)
)

// checkImageRef validates the app image answer before anything is written.
//
// A bare name is the mistake worth catching by name. Docker reads
// "mast-foundation" as docker.io/library/mast-foundation — the namespace for
// Docker Hub's official images — so the pull fails with "pull access denied
// … may require 'docker login'", a message about logging in for an image that
// was never going to exist. An app's own image always has an owner, and
// usually a registry.
func checkImageRef(s string) error {
	switch {
	case s == "":
		return errors.New("an image is required, e.g. ghcr.io/<owner>/<repo>:latest")
	case strings.ContainsAny(s, " \t"):
		return errors.New("an image reference can't contain spaces")
	case strings.Contains(s, "://"):
		return errors.New("enter the image without https:// — e.g. ghcr.io/<owner>/<repo>:latest")
	}

	name, digest, hasDigest := strings.Cut(s, "@")
	if hasDigest && !imageDigestRe.MatchString(digest) {
		return fmt.Errorf("%q isn't a valid image digest", digest)
	}
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		tag := name[i+1:]
		name = name[:i]
		if !imageTagRe.MatchString(tag) {
			return fmt.Errorf("%q isn't a valid image tag", tag)
		}
	}

	parts := strings.Split(name, "/")
	if len(parts) == 1 {
		return fmt.Errorf("%q has no registry or owner, so docker would look for an official Docker Hub "+
			"image of that name. Use the full path your CI pushes, e.g. ghcr.io/<owner>/%s:latest", s, name)
	}

	path := parts
	if first := parts[0]; strings.ContainsAny(first, ".:") || first == "localhost" {
		if !imageHostRe.MatchString(first) {
			return fmt.Errorf("%q isn't a valid registry host", first)
		}
		path = parts[1:]
		if len(path) == 1 {
			switch strings.ToLower(first) {
			case "docker.io", "index.docker.io", "registry-1.docker.io":
				// docker.io/app is the official-image namespace again,
				// spelled out.
				return fmt.Errorf("%q names an official Docker Hub image, not an app's own — "+
					"use <user>/%s on Docker Hub, or the path your CI pushes", s, path[0])
			case "ghcr.io":
				// GitHub's registry always puts images under an owner.
				return fmt.Errorf("%q has no owner between the registry and the image name — "+
					"e.g. ghcr.io/<owner>/%s", s, path[0])
			}
			// A self-hosted registry can legitimately serve registry.example.com/app.
		}
	}
	for _, c := range path {
		if c != strings.ToLower(c) {
			return fmt.Errorf("%q has capital letters; docker image paths must be lowercase "+
				"(GitHub's own build lowercases the owner and repo name, e.g. %s)", s, strings.ToLower(name))
		}
		if !imageComponentRe.MatchString(c) {
			return fmt.Errorf("%q isn't a valid image name component in %q", c, s)
		}
	}
	return nil
}

// validateImageRef is a survey validator for the app image.
func validateImageRef(ans interface{}) error {
	s, _ := ans.(string)
	return checkImageRef(strings.TrimSpace(s))
}

// preflightAppImage pulls the app image the way the stack will run it, before
// the TLS bootstrap starts anything.
//
// Without it the first pull happens inside the bootstrap, as a side effect of
// starting nginx (which depends on app). A missing or private image then
// surfaces as "TLS bootstrap: start nginx: exit status 1", with postgres and
// nginx listed as "Interrupted" and "No such image" — three wrong leads and a
// certificate step blamed for a registry problem.
func preflightAppImage(proj compose.Project, answered string) error {
	image := composeServiceImage(proj, "app")
	if image != "" && image != answered {
		fmt.Printf("⚠ %s sets the app image to %q itself, so your answer (%q) isn't used.\n",
			proj.File, image, answered)
		fmt.Printf("  To use APP_IMAGE, the app service needs:  image: ${APP_IMAGE}\n\n")
	}
	if image == "" {
		image = answered
	}

	fmt.Printf("Pulling the app image %s...\n", image)
	out, err := proj.Output("pull", "app")
	if err == nil {
		fmt.Println("✓ App image pulled")
		fmt.Println()
		return nil
	}

	fmt.Println(out)
	fmt.Println()
	return errors.New(pullFailureHint(image, out))
}

// composeServiceImage is the image compose resolves for service, with the
// env file applied, or "" if that can't be determined.
func composeServiceImage(proj compose.Project, service string) string {
	out, err := proj.Output("config", "--format", "json")
	if err != nil {
		return ""
	}
	var cfg struct {
		Services map[string]struct {
			Image string `json:"image"`
		} `json:"services"`
	}
	// compose can print warnings ahead of the JSON.
	if i := strings.Index(out, "{"); i > 0 {
		out = out[i:]
	}
	if json.Unmarshal([]byte(out), &cfg) != nil {
		return ""
	}
	return cfg.Services[service].Image
}

// pullFailureHint turns docker's pull error into what to do about it.
func pullFailureHint(image, out string) string {
	lower := strings.ToLower(out)
	registry := "ghcr.io"
	if first, _, ok := strings.Cut(image, "/"); ok && strings.ContainsAny(first, ".:") {
		registry = first
	}

	switch {
	case strings.Contains(lower, "manifest unknown"),
		strings.Contains(lower, "not found: manifest"),
		strings.Contains(lower, "manifest for") && strings.Contains(lower, "not found"):
		return fmt.Sprintf("the image %s has no such tag yet. If CI builds it, check that the "+
			"build-and-push job has succeeded at least once (the repo's Actions tab), then re-run setup", image)

	case strings.Contains(lower, "denied"),
		strings.Contains(lower, "unauthorized"),
		strings.Contains(lower, "repository does not exist"),
		strings.Contains(lower, "requested access to the resource"):
		return fmt.Sprintf("couldn't pull %s: it doesn't exist, or it's private and this server isn't logged in.\n"+
			"  1. Check the name matches what CI pushes (for GitHub: ghcr.io/<owner>/<repo>:latest, all lowercase).\n"+
			"  2. If the package is private, log in as root, since serv-kun runs docker as root:\n"+
			"       sudo docker login %s -u <github-username>\n"+
			"     using a classic personal access token with only the read:packages scope as the password.\n"+
			"  3. Check with:  sudo docker pull %s\n"+
			"then re-run setup. Nothing has been started and no certificate was requested", image, registry, image)

	case strings.Contains(lower, "no such host"),
		strings.Contains(lower, "i/o timeout"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "tls handshake timeout"):
		return fmt.Sprintf("couldn't reach the registry for %s — check this server's DNS and outbound "+
			"HTTPS, then re-run setup", image)
	}
	return fmt.Sprintf("pulling %s failed (output above). Fix that and re-run setup — nothing has been "+
		"started and no certificate was requested", image)
}
