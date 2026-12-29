// Package edge is the front proxy that lets several stacks share one server.
//
// Each serv-kun stack has its own nginx, which publishes ports 80 and 443 —
// so only one stack can run on a server. With the edge, one nginx of
// serv-kun's own owns those ports and routes by domain:
//
//   - 443 is passed through untouched, routed by the name the visitor's TLS
//     handshake asks for (SNI). Each stack's nginx keeps its certificates,
//     its renewals and its configuration, exactly as on a server of its own.
//   - 80 is routed by Host, for Let's Encrypt's challenges and the redirect
//     to HTTPS.
//
// A stack joins it through a compose override (compose.OverrideFile): its
// nginx gives up the host ports and joins the edge's network under an alias.
//
// Real visitor IPs: each stack's nginx takes the visitor's address from
// Cloudflare's CF-Connecting-IP header, but only for connections from
// Cloudflare's own ranges — behind the edge, every connection comes from the
// edge instead. For a stack behind Cloudflare the edge accepts only
// Cloudflare's ranges, and the stack's nginx is told to trust the edge: the
// header can then only have come from Cloudflare, as before.
package edge

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/lahat-m/serv-kun/internal/standard"
	"github.com/lahat-m/serv-kun/internal/system"
)

// Dir holds the edge: its compose file, its nginx configuration under conf/,
// and one file per site under sites/.
var Dir = "/etc/serv-kun/edge"

const (
	// Network is the docker network the edge reaches the sites' nginx on.
	Network = "serv-kun-edge"
	// ProjectName and Container name the edge's compose project and its one
	// container.
	ProjectName = "serv-kun-edge"
	Container   = "serv-kun-edge"
	// Image is the standard nginx, the stacks' own: a branch whose tag is
	// rebuilt with nginx's and Alpine's fixes, which the nightly update pulls.
	Image = standard.NginxImage

	// RealIPFile, in Dir, is mounted into the nginx of each stack behind
	// Cloudflare, telling it to trust the edge.
	RealIPFile = "stack-realip.conf"
	// cloudflareFile, in Dir, keeps the Cloudflare ranges last fetched.
	cloudflareFile = "cloudflare-ranges.txt"
)

// Site is a stack served through the edge.
type Site struct {
	Project string   `json:"project"` // compose project name
	Dir     string   `json:"dir"`     // the stack's directory
	Domains []string `json:"domains"`
	// CloudflareOnly: the domains are proxied through Cloudflare, and the
	// edge refuses connections for them from anywhere else.
	CloudflareOnly bool `json:"cloudflare_only"`
	// Memory is the app's memory limit, in compose's notation ("1g").
	Memory string `json:"memory,omitempty"`
}

// Alias is the name the edge reaches the site's nginx by, on Network.
func (s Site) Alias() string {
	return "site-" + strings.ReplaceAll(s.Project, "_", "-")
}

// ── Registry ───────────────────────────────────────────────────────────

func sitesDir() string { return filepath.Join(Dir, "sites") }

// LoadSites reads every registered site, sorted by project.
func LoadSites() ([]Site, error) {
	entries, err := os.ReadDir(sitesDir())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var sites []Site
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(sitesDir(), e.Name()))
		if err != nil {
			return nil, err
		}
		var s Site
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Join(sitesDir(), e.Name()), err)
		}
		sites = append(sites, s)
	}
	sort.Slice(sites, func(i, j int) bool { return sites[i].Project < sites[j].Project })
	return sites, nil
}

// SaveSite registers s, or updates it.
func SaveSite(s Site) error {
	if err := os.MkdirAll(sitesDir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return system.AtomicWriteFile(filepath.Join(sitesDir(), s.Project+".json"), append(data, '\n'), 0o644)
}

// RemoveSite unregisters project. Removing one that isn't there is not an error.
func RemoveSite(project string) error {
	err := os.Remove(filepath.Join(sitesDir(), project+".json"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Find returns the site of project.
func Find(sites []Site, project string) (Site, bool) {
	for _, s := range sites {
		if s.Project == project {
			return s, true
		}
	}
	return Site{}, false
}

// Owner returns the site other than project that serves domain.
func Owner(sites []Site, domain, project string) (Site, bool) {
	for _, s := range sites {
		if s.Project == project {
			continue
		}
		for _, d := range s.Domains {
			if strings.EqualFold(d, domain) {
				return s, true
			}
		}
	}
	return Site{}, false
}

// Replace returns sites with s in place of the site of the same project, or
// added.
func Replace(sites []Site, s Site) []Site {
	out := []Site{s}
	for _, o := range sites {
		if o.Project != s.Project {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Project < out[j].Project })
	return out
}

var domainRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// ValidDomain reports whether d is a lowercase DNS name the edge can route.
func ValidDomain(d string) bool {
	return len(d) <= 253 && domainRE.MatchString(d)
}

// ── Memory ─────────────────────────────────────────────────────────────

var memoryRE = regexp.MustCompile(`^([0-9]+)([mg])$`)

// MinMemory is the least an app limit can be: below it the JVM's memory
// calculator has no heap left after the space it sets aside for threads,
// classes and compiled code.
const MinMemory = 512 << 20

// ParseMemory reads a limit such as "768m" or "1g".
func ParseMemory(s string) (int64, error) {
	m := memoryRE.FindStringSubmatch(strings.ToLower(strings.TrimSpace(s)))
	if m == nil {
		return 0, fmt.Errorf("%q is not a memory size — write it like 768m or 1g", s)
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	if m[2] == "g" {
		n <<= 30
	} else {
		n <<= 20
	}
	if n < MinMemory {
		return 0, fmt.Errorf("%s is too little for a Spring Boot app — give it at least 512m", s)
	}
	return n, nil
}

// FormatMemory writes n in compose's notation, in whole megabytes or gigabytes.
func FormatMemory(n int64) string {
	if n%(1<<30) == 0 {
		return fmt.Sprintf("%dg", n>>30)
	}
	return fmt.Sprintf("%dm", n>>20)
}

// What a stack needs besides its app — postgres, nginx, certbot and the
// backup loop, idle — and what the server needs for itself: the system,
// docker, and the edge.
const (
	StackOverhead = 200 << 20
	SystemReserve = 600 << 20
)

// Budget sets the apps' memory limits against the server's memory.
type Budget struct {
	Total     int64    // the server's memory
	Limits    int64    // the apps' limits, summed
	Overhead  int64    // everything else
	Unlimited []string // projects whose app has no limit
}

// PlanBudget adds up what sites would take of total.
func PlanBudget(total int64, sites []Site) Budget {
	b := Budget{Total: total, Overhead: SystemReserve}
	for _, s := range sites {
		b.Overhead += StackOverhead
		n, err := ParseMemory(s.Memory)
		if err != nil {
			b.Unlimited = append(b.Unlimited, s.Project)
			continue
		}
		b.Limits += n
	}
	return b
}

// Spare is what is left over; negative when the limits add up to more than
// the server has.
func (b Budget) Spare() int64 { return b.Total - b.Limits - b.Overhead }

// FitEach is the largest limit, in steps of 64m, that n apps can each have
// on a server of total.
func FitEach(total int64, n int) int64 {
	if n < 1 {
		n = 1
	}
	each := (total - SystemReserve - int64(n)*StackOverhead) / int64(n)
	return each / (64 << 20) * (64 << 20)
}

// ── Cloudflare ─────────────────────────────────────────────────────────

var cidrRE = regexp.MustCompile(`^[0-9a-fA-F:.]+/[0-9]{1,3}$`)

// ParseRanges reads one CIDR per line, as https://www.cloudflare.com/ips-v4
// serves them, refusing anything else: a page that isn't the list must not
// become the allowlist.
func ParseRanges(text string) ([]string, error) {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !cidrRE.MatchString(line) {
			return nil, fmt.Errorf("%q is not an address range", line)
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return nil, errors.New("no address ranges")
	}
	return out, nil
}

// SavedRanges is the Cloudflare list last fetched, or nil.
func SavedRanges() []string {
	data, err := os.ReadFile(filepath.Join(Dir, cloudflareFile))
	if err != nil {
		return nil
	}
	r, err := ParseRanges(string(data))
	if err != nil {
		return nil
	}
	return r
}

// SaveRanges keeps a freshly fetched Cloudflare list.
func SaveRanges(r []string) error {
	if err := os.MkdirAll(Dir, 0o755); err != nil {
		return err
	}
	return system.AtomicWriteFile(filepath.Join(Dir, cloudflareFile), []byte(strings.Join(r, "\n")+"\n"), 0o644)
}

// ── Generated files ────────────────────────────────────────────────────

const generated = "# Written by serv-kun (springboot edge), which rewrites it: change it with that\n# command, not by hand.\n"

// NginxConf renders the edge's nginx configuration for sites. cloudflare is
// Cloudflare's address ranges.
func NginxConf(sites []Site, cloudflare []string) string {
	var b strings.Builder
	b.WriteString(generated)
	b.WriteString(`#
# The front proxy for every site on this server. HTTPS is passed through
# untouched, routed by the name the visitor asked for (SNI), so each site's own
# nginx keeps its certificates and configuration. Plain HTTP is routed by Host,
# for Let's Encrypt's challenges and the redirect to HTTPS. A site behind
# Cloudflare is reachable only from Cloudflare's addresses, so that its nginx
# can believe the visitor address in CF-Connecting-IP.

worker_processes auto;
error_log /dev/stderr warn;

events {
    worker_connections 4096;
}

stream {
    # Docker's DNS, asked when a connection arrives: a site that is down, or
    # not started yet, fails alone, and the proxy starts whatever state the
    # sites are in.
    resolver 127.0.0.11 valid=10s ipv6=off;
    resolver_timeout 5s;

`)
	writeGeo(&b, cloudflare)
	b.WriteString("\n    map \"$from_cloudflare:$ssl_preread_server_name\" $site {\n")
	writeRoutes(&b, sites, ":443")
	b.WriteString(`        # No such site, or not through Cloudflare: nothing listens there.
        default 127.0.0.1:1;
    }

    server {
        listen 443;
        ssl_preread on;
        proxy_pass $site;
        proxy_connect_timeout 5s;
    }
}

http {
    server_tokens off;
    access_log off;
    resolver 127.0.0.11 valid=10s ipv6=off;
    resolver_timeout 5s;

`)
	writeGeo(&b, cloudflare)
	b.WriteString("\n    map \"$from_cloudflare:$host\" $site {\n")
	writeRoutes(&b, sites, "")
	b.WriteString(`        default "";
    }

    server {
        listen 80 default_server;
        if ($site = "") {
            return 444;
        }
        location / {
            proxy_pass http://$site:80;
            proxy_set_header Host $host;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
            proxy_set_header X-Forwarded-Proto http;
            proxy_connect_timeout 5s;
        }
    }
}
`)
	return b.String()
}

func writeGeo(b *strings.Builder, cloudflare []string) {
	b.WriteString("    geo $from_cloudflare {\n        default 0;\n")
	for _, c := range cloudflare {
		fmt.Fprintf(b, "        %s 1;\n", c)
	}
	b.WriteString("    }\n")
}

func writeRoutes(b *strings.Builder, sites []Site, port string) {
	for _, s := range sites {
		if s.CloudflareOnly {
			fmt.Fprintf(b, "        # %s, behind Cloudflare\n", s.Project)
		} else {
			fmt.Fprintf(b, "        # %s\n", s.Project)
		}
		for _, d := range s.Domains {
			fmt.Fprintf(b, "        \"1:%s\" %s%s;\n", d, s.Alias(), port)
			if !s.CloudflareOnly {
				fmt.Fprintf(b, "        \"0:%s\" %s%s;\n", d, s.Alias(), port)
			}
		}
	}
}

// ComposeFile is the edge's compose file. The configuration is mounted as a
// directory, not a file: a file mount keeps the inode it started with, and
// would never see the configuration being replaced.
func ComposeFile() string {
	return generated + `
name: ` + ProjectName + `
services:
  edge:
    image: ` + Image + `
    container_name: ` + Container + `
    restart: unless-stopped
    command: ["nginx", "-c", "/etc/nginx/serv-kun/nginx.conf", "-g", "daemon off;"]
    ports:
      - "80:80"
      - "443:443"
    volumes:
      - ./conf:/etc/nginx/serv-kun:ro
    networks:
      - ` + Network + `
    mem_limit: 128m
networks:
  ` + Network + `:
    external: true
`
}

// StackOverride is the compose override that puts a stack behind the edge.
// nginxService is the service that published 80 and 443, nginxNetworks the
// networks it is on — listed again, so that nginx keeps reaching the app
// whatever compose makes of a list of networks merged with a mapping, and
// when the stack's file names none and compose's default network is
// implied — and appService the one that gets the memory limit, or "".
func StackOverride(s Site, composeFile, envFile, nginxService string, nginxNetworks []string, appService string) string {
	var b strings.Builder
	b.WriteString(generated)
	fmt.Fprintf(&b, `#
# Not part of the repository: it says how this server runs the stack. %s's
# own nginx gives up ports 80 and 443 to the server's front proxy, which
# reaches it on the %s network as %s.
#
# serv-kun includes this file in every compose command it runs. To run compose
# yourself, name both files:
#   sudo docker compose -f %s -f serv-kun.override.yml --env-file %s ...
services:
  %s:
    ports: !reset []
    networks:
`, s.Project, Network, s.Alias(), composeFile, envFile, nginxService)
	for _, n := range nginxNetworks {
		if n != Network {
			fmt.Fprintf(&b, "      %s: {}\n", n)
		}
	}
	fmt.Fprintf(&b, "      %s:\n        aliases:\n          - %s\n", Network, s.Alias())
	if s.CloudflareOnly {
		fmt.Fprintf(&b, "    volumes:\n      - %s:/etc/nginx/conf.d/serv-kun-edge.conf:ro\n", filepath.Join(Dir, RealIPFile))
	}
	if appService != "" && s.Memory != "" {
		fmt.Fprintf(&b, "  %s:\n    mem_limit: %s\n", appService, s.Memory)
	}
	fmt.Fprintf(&b, "networks:\n  %s:\n    external: true\n", Network)
	return b.String()
}

// RealIPConf tells a stack's nginx to trust connections from the edge's
// network as it trusts Cloudflare's: the edge lets a Cloudflare-only site be
// reached from Cloudflare alone, so CF-Connecting-IP on such a connection
// was set by Cloudflare. Any container on that network is an nginx serv-kun
// put there.
func RealIPConf(subnets []string) string {
	var b strings.Builder
	b.WriteString(generated)
	b.WriteString("#\n# Connections from the server's front proxy, which passes only Cloudflare's on.\n")
	for _, n := range subnets {
		fmt.Fprintf(&b, "set_real_ip_from %s;\n", n)
	}
	return b.String()
}
