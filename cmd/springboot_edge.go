package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lahat-m/serv-kun/internal/compose"
	"github.com/lahat-m/serv-kun/internal/dns"
	"github.com/lahat-m/serv-kun/internal/edge"
	"github.com/lahat-m/serv-kun/internal/envfile"
	"github.com/lahat-m/serv-kun/internal/healthcheck"
	"github.com/lahat-m/serv-kun/internal/stacklock"
	"github.com/spf13/cobra"
)

var springbootEdgeCmd = &cobra.Command{
	Use:   "edge",
	Short: "Serve this stack through the server's shared front proxy, so several sites can share one server",
	Long: `Each stack's nginx publishes ports 80 and 443, so only one stack can run on a
server. edge puts a front proxy of serv-kun's own on those ports, routing each
domain to its stack's nginx: HTTPS passes through untouched, so every stack
keeps its own certificates, renewals and nginx configuration.

Run it in each stack's directory. The first run sets the proxy up and moves the
stack behind it (the site is unreachable for a few seconds); after that,
'springboot setup' of a new stack joins the proxy by itself.

It also gives the app a memory limit (--memory, 1g unless given). Without one,
every Java app sizes itself to the whole server, and several of them ask for
more memory than there is.

How this server runs the stack goes in serv-kun.override.yml beside the compose
file, not into the repository — a deploy's git pull leaves it alone, and every
serv-kun command includes it.

For a site behind Cloudflare (detected from its DNS; see --cloudflare), the
proxy accepts connections only from Cloudflare, which is what lets the stack's
nginx keep believing the visitor address Cloudflare sends.`,
	Example: `  cd /opt/kuniel && sudo serv-kun springboot edge
  sudo serv-kun springboot edge --memory 768m
  sudo serv-kun springboot edge --list
  sudo serv-kun springboot edge --remove`,
	Args: cobra.NoArgs,
	RunE: runSpringbootEdge,
}

func init() {
	f := springbootEdgeCmd.Flags()
	f.StringArray("domain", nil, "a domain the stack serves (repeatable; default: APP_DOMAIN from the env file)")
	f.String("memory", "", "the app's memory limit, such as 768m or 1g (default: the limit it had, or "+defaultAppMemory+")")
	f.String("cloudflare", "auto", "accept the site's traffic only from Cloudflare: auto (when its DNS is proxied by Cloudflare), yes or no")
	f.Bool("remove", false, "take this stack off the front proxy")
	f.Bool("list", false, "list the sites on this server's front proxy")
}

const (
	defaultAppMemory  = "1g"
	edgeHealthTimeout = 3 * time.Minute
)

type edgeOptions struct {
	domains    []string
	memory     string
	cloudflare string // auto, yes or no
}

// edgeStack is what joining the edge needs to know about a stack.
type edgeStack struct {
	proj          compose.Project
	nginx         string   // the service that publishes 80 and 443
	nginxNetworks []string // the networks it is on
	app           string   // the service that gets the memory limit, or ""
}

func (st edgeStack) services() []string {
	if st.app == "" {
		return []string{st.nginx}
	}
	return []string{st.nginx, st.app}
}

func runSpringbootEdge(cmd *cobra.Command, _ []string) error {
	requireRoot(cmd)
	if list, _ := cmd.Flags().GetBool("list"); list {
		printBanner("springboot edge --list")
		return printEdgeSites()
	}
	printBanner("springboot edge")

	proj, err := absProject(projectFromFlags(cmd))
	if err != nil {
		return err
	}
	unlock, err := lockStack(proj, "springboot edge")
	defer unlock()
	if err != nil {
		return err
	}

	if remove, _ := cmd.Flags().GetBool("remove"); remove {
		return removeFromEdge(proj)
	}

	var opts edgeOptions
	opts.domains, _ = cmd.Flags().GetStringArray("domain")
	opts.memory, _ = cmd.Flags().GetString("memory")
	opts.cloudflare, _ = cmd.Flags().GetString("cloudflare")

	site, st, err := planEdgeSite(proj, opts)
	if err != nil {
		return err
	}
	if err := joinEdge(site, st, true); err != nil {
		return err
	}

	if len(runningServices(proj, st.services())) > 0 {
		url := "https://" + site.Domains[0] + "/actuator/health"
		fmt.Printf("\nWaiting for %s to become healthy...\n", url)
		if err := healthcheck.WaitHealthy(url, edgeHealthTimeout, 3*time.Second); err != nil {
			fmt.Printf("! %s\n  Look at the app with: sudo serv-kun springboot logs\n", err)
		} else {
			fmt.Println("✓ Healthy, through the front proxy")
		}
	}
	fmt.Println()
	return printEdgeSites()
}

// planEdgeSite works out, and checks, how the stack in proj joins the edge,
// changing nothing.
func planEdgeSite(proj compose.Project, opts edgeOptions) (edge.Site, edgeStack, error) {
	// The stack as its repository defines it: with the override, its nginx
	// publishes nothing, and couldn't be told from any other service.
	base := proj
	base.NoOverride = true
	cfg, err := composeConfig(base)
	if err != nil {
		return edge.Site{}, edgeStack{}, err
	}

	st := edgeStack{proj: proj}
	for _, name := range sortedServiceNames(cfg) {
		if cfg.Services[name].publishes(443) {
			if st.nginx != "" {
				return edge.Site{}, st, fmt.Errorf("both %s and %s publish port 443 — the front proxy needs the stack's one web server", st.nginx, name)
			}
			st.nginx = name
		}
	}
	if st.nginx == "" {
		return edge.Site{}, st, fmt.Errorf("no service in %s publishes port 443. The front proxy passes HTTPS on to the "+
			"stack's own nginx, as the stacks serv-kun scaffolds have", proj.File)
	}
	for n := range cfg.Services[st.nginx].Networks {
		st.nginxNetworks = append(st.nginxNetworks, n)
	}
	sort.Strings(st.nginxNetworks)
	if _, ok := cfg.Services["app"]; ok {
		st.app = "app"
	}

	if err := checkComposeOverrides(); err != nil {
		return edge.Site{}, st, err
	}
	if err := checkStackClashes(proj, cfg); err != nil {
		return edge.Site{}, st, err
	}
	if taken := webPortsTakenBy(cfg.Name, edge.Container); taken != "" {
		return edge.Site{}, st, fmt.Errorf("the front proxy needs ports 80 and 443, and they are taken: %s. "+
			"A stack that has them goes behind the proxy first — in its directory: sudo serv-kun springboot edge", taken)
	}

	sites, err := edge.LoadSites()
	if err != nil {
		return edge.Site{}, st, err
	}
	prev, registered := edge.Find(sites, cfg.Name)
	if registered && realDir(prev.Dir) != realDir(proj.Dir) {
		return edge.Site{}, st, fmt.Errorf("the front proxy already serves a stack named %s, from %s — "+
			"give this one another compose project name (a top-level name: in %s)", cfg.Name, prev.Dir, proj.File)
	}

	domains, err := edgeDomains(proj, opts.domains, prev.Domains)
	if err != nil {
		return edge.Site{}, st, err
	}
	for _, d := range domains {
		if other, ok := edge.Owner(sites, d, cfg.Name); ok {
			return edge.Site{}, st, fmt.Errorf("%s is already served by the stack %s (%s)", d, other.Project, other.Dir)
		}
	}

	memory := ""
	if st.app != "" {
		memory = firstNonEmpty(opts.memory, prev.Memory, defaultAppMemory)
		n, err := edge.ParseMemory(memory)
		if err != nil {
			return edge.Site{}, st, err
		}
		memory = edge.FormatMemory(n)
	} else if opts.memory != "" {
		return edge.Site{}, st, fmt.Errorf("--memory: %s has no service named app to limit", proj.File)
	}

	cloudflare, err := edgeCloudflare(opts.cloudflare, domains)
	if err != nil {
		return edge.Site{}, st, err
	}

	site := edge.Site{Project: cfg.Name, Dir: proj.Dir, Domains: domains, CloudflareOnly: cloudflare, Memory: memory}
	fmt.Printf("\n%s behind the front proxy:\n", site.Project)
	fmt.Printf("  - domains:    %s\n", strings.Join(domains, ", "))
	if cloudflare {
		fmt.Println("  - traffic:    from Cloudflare only")
	} else {
		fmt.Println("  - traffic:    from anywhere")
	}
	if memory != "" {
		fmt.Printf("  - app memory: %s at most\n", memory)
	}
	warnEdgeBudget(edge.Replace(sites, site), false)
	return site, st, nil
}

// edgeDomains is the domains asked for, else APP_DOMAIN, else those the site
// had — lowercased, checked and without repeats.
func edgeDomains(proj compose.Project, asked, had []string) ([]string, error) {
	domains := asked
	if len(domains) == 0 {
		if env, err := envfile.Read(filepath.Join(proj.Dir, proj.EnvFile)); err == nil && env["APP_DOMAIN"] != "" {
			domains = []string{env["APP_DOMAIN"]}
		}
	}
	if len(domains) == 0 {
		domains = had
	}
	if len(domains) == 0 {
		return nil, fmt.Errorf("name the domain with --domain — %s sets no APP_DOMAIN", proj.EnvFile)
	}
	var out []string
	for _, d := range domains {
		d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
		if !edge.ValidDomain(d) {
			return nil, fmt.Errorf("%q is not a domain name", d)
		}
		if !contains(out, d) {
			out = append(out, d)
		}
	}
	return out, nil
}

func edgeCloudflare(mode string, domains []string) (bool, error) {
	switch mode {
	case "yes":
		return true, nil
	case "no":
		return false, nil
	case "auto", "":
	default:
		return false, fmt.Errorf("--cloudflare is auto, yes or no, not %q", mode)
	}
	all := true
	for _, r := range dns.CheckDomains(domains, "") {
		if r.Proxied {
			fmt.Printf("  ✓ %s is proxied by Cloudflare\n", r.Domain)
			continue
		}
		all = false
		if len(r.ResolvedIPs) == 0 {
			fmt.Printf("  - %s is not proxied by Cloudflare (%v)\n", r.Domain, r.Err)
		} else {
			fmt.Printf("  - %s is not proxied by Cloudflare (it resolves to %s)\n", r.Domain, strings.Join(r.ResolvedIPs, ", "))
		}
	}
	if !all {
		fmt.Println("    The proxy accepts its traffic from anywhere, and its nginx sees the proxy's address as the")
		fmt.Println("    visitor's. Behind Cloudflare, it sees the real one.")
	}
	return all, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// checkComposeOverrides refuses a compose too old for the override's
// `ports: !reset []`, which takes the published ports away (2.24.4).
func checkComposeOverrides() error {
	out, err := exec.Command("docker", "compose", "version", "--short").Output()
	if err != nil {
		return fmt.Errorf("docker compose version: %w", err)
	}
	v := strings.TrimPrefix(strings.TrimSpace(string(out)), "v")
	if !versionAtLeast(v, 2, 24, 4) {
		return fmt.Errorf("docker compose %s can't take a service's published ports away in an override — "+
			"update docker (compose 2.24.4 or later)", v)
	}
	return nil
}

var versionRE = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)`)

func versionAtLeast(v string, major, minor, patch int) bool {
	m := versionRE.FindStringSubmatch(v)
	if m == nil {
		return false
	}
	got := [3]int{}
	for i := range got {
		got[i], _ = strconv.Atoi(m[i+1])
	}
	want := [3]int{major, minor, patch}
	for i := range got {
		if got[i] != want[i] {
			return got[i] > want[i]
		}
	}
	return true
}

// joinEdge puts site behind the edge, setting the edge up if it isn't yet.
// With recreate, the stack's nginx and app are recreated on the override
// straight away; without, the caller is about to start them (setup).
func joinEdge(site edge.Site, st edgeStack, recreate bool) error {
	unlock, err := lockEdge()
	defer unlock()
	if err != nil {
		return err
	}
	sites, err := edge.LoadSites()
	if err != nil {
		return err
	}
	all := edge.Replace(sites, site)

	subnets, err := ensureEdgeNetwork()
	if err != nil {
		return err
	}
	if err := writeInPlace(filepath.Join(edge.Dir, edge.RealIPFile), edge.RealIPConf(subnets)); err != nil {
		return err
	}
	conf := edge.NginxConf(all, cloudflareRanges())
	fmt.Println("\nChecking the front proxy's configuration...")
	if err := stageEdgeConf(conf); err != nil {
		return err
	}

	// From here the stack changes: remember how it was, to put it back.
	overridePath := filepath.Join(st.proj.Dir, compose.OverrideFile)
	oldOverride, hadOverride := readFileIfExists(overridePath)
	prevSite, wasRegistered := edge.Find(sites, site.Project)
	oldConf, hadConf := readFileIfExists(edgeConfPath())
	undo := func(cause error) error {
		fmt.Printf("\n✗ %v\nPutting things back...\n", cause)
		if hadOverride {
			_ = os.WriteFile(overridePath, oldOverride, 0o644)
		} else {
			_ = os.Remove(overridePath)
		}
		if wasRegistered {
			_ = edge.SaveSite(prevSite)
		} else {
			_ = edge.RemoveSite(site.Project)
		}
		if hadConf {
			if err := stageEdgeConf(string(oldConf)); err == nil {
				_ = installEdge(string(oldConf))
			}
		} else if len(sites) == 0 {
			_ = edgeProject().Run("down")
		}
		if running := runningServices(st.proj, st.services()); recreate && len(running) > 0 {
			_ = st.proj.Run(append([]string{"up", "-d", "--no-deps"}, running...)...)
		}
		return fmt.Errorf("putting %s behind the front proxy failed: %w", site.Project, cause)
	}

	override := edge.StackOverride(site, st.proj.File, st.proj.EnvFile, st.nginx, st.nginxNetworks, st.app)
	if err := os.WriteFile(overridePath, []byte(override), 0o644); err != nil {
		return undo(err)
	}
	excludeFromGit(st.proj.Dir, compose.OverrideFile)
	if err := edge.SaveSite(site); err != nil {
		return undo(err)
	}
	fmt.Printf("✓ Wrote %s\n", overridePath)

	if recreate {
		// Only what runs: a stack that isn't up yet — one being moved here,
		// its database still to be restored — must not have its app started
		// on an empty database by this.
		running := runningServices(st.proj, st.services())
		if len(running) == 0 {
			fmt.Println("\nThe stack isn't running; it starts behind the proxy on its next deploy.")
		} else {
			fmt.Printf("\nRecreating %s on the override (the app restarts if its memory limit changed)...\n",
				strings.Join(running, " and "))
			if err := st.proj.Run(append([]string{"up", "-d", "--no-deps"}, running...)...); err != nil {
				return undo(fmt.Errorf("compose up: %w", err))
			}
		}
	}

	fmt.Println("\nStarting the front proxy with the new configuration...")
	if err := installEdge(conf); err != nil {
		return undo(err)
	}
	fmt.Printf("✓ The front proxy serves %s\n", strings.Join(site.Domains, ", "))
	return nil
}

// removeFromEdge takes the stack in proj off the edge. The last site to go
// takes the edge with it, and gets ports 80 and 443 back.
func removeFromEdge(proj compose.Project) error {
	base := proj
	base.NoOverride = true
	cfg, err := composeConfig(base)
	if err != nil {
		return err
	}
	unlock, err := lockEdge()
	defer unlock()
	if err != nil {
		return err
	}
	sites, err := edge.LoadSites()
	if err != nil {
		return err
	}
	site, registered := edge.Find(sites, cfg.Name)
	if !registered && !proj.HasOverride() {
		return fmt.Errorf("%s is not served through the front proxy", cfg.Name)
	}
	var remaining []edge.Site
	for _, s := range sites {
		if s.Project != cfg.Name {
			remaining = append(remaining, s)
		}
	}
	nginx := ""
	for _, name := range sortedServiceNames(cfg) {
		if cfg.Services[name].publishes(443) {
			nginx = name
		}
	}
	services := []string{}
	if nginx != "" {
		services = append(services, nginx)
	}
	if _, ok := cfg.Services["app"]; ok {
		services = append(services, "app")
	}
	overridePath := filepath.Join(proj.Dir, compose.OverrideFile)

	if len(remaining) == 0 {
		fmt.Println("It is the only site on the front proxy, so the proxy goes, and the stack's own nginx takes ports 80 and 443 back.")
		if err := edgeProject().Run("down"); err != nil {
			return fmt.Errorf("stop the front proxy: %w", err)
		}
		if err := edge.RemoveSite(cfg.Name); err != nil {
			return err
		}
		if err := os.Remove(overridePath); err != nil && !os.IsNotExist(err) {
			return err
		}
		if running := runningServices(proj, services); len(running) > 0 {
			if err := proj.Run(append([]string{"up", "-d", "--no-deps"}, running...)...); err != nil {
				return fmt.Errorf("compose up: %w", err)
			}
		}
		fmt.Printf("\n✓ %s runs on its own again.\n", cfg.Name)
		return nil
	}

	conf := edge.NginxConf(remaining, cloudflareRanges())
	if err := stageEdgeConf(conf); err != nil {
		return err
	}
	if err := installEdge(conf); err != nil {
		return err
	}
	if err := edge.RemoveSite(cfg.Name); err != nil {
		return err
	}
	if err := os.Remove(overridePath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if nginx != "" {
		// Without the override it would want 80 and 443, which the proxy
		// keeps for the other sites.
		_ = proj.Run("stop", nginx)
	}
	names := make([]string, len(remaining))
	for i, s := range remaining {
		names[i] = s.Project
	}
	fmt.Printf("\n✓ %s (%s) is no longer served from this server: the front proxy keeps ports 80 and 443 for %s.\n",
		cfg.Name, strings.Join(site.Domains, ", "), strings.Join(names, ", "))
	fmt.Printf("  Its other containers still run. To take it down: cd %s && %s\n", proj.Dir, proj.CommandLine("down"))
	return nil
}

// ── The edge itself ────────────────────────────────────────────────────

func edgeProject() compose.Project {
	return compose.Project{Dir: edge.Dir, File: "docker-compose.yml", EnvFile: ".env"}
}

func edgeConfPath() string { return filepath.Join(edge.Dir, "conf", "nginx.conf") }

func stagingConfPath() string { return filepath.Join(edge.Dir, "staging", "nginx.conf") }

// lockEdge keeps two commands from rewriting the edge at once — the update
// timers of two stacks, say. Always taken after the stack's own lock.
func lockEdge() (func(), error) {
	if err := os.MkdirAll(edge.Dir, 0o755); err != nil {
		return func() {}, err
	}
	l, err := stacklock.Acquire(edge.Dir, "the front proxy", stackLockWait, func(holder string) {
		fmt.Printf("Waiting for another serv-kun command changing the front proxy: %s\n", holder)
	})
	if err != nil {
		return func() {}, err
	}
	return l.Release, nil
}

// ensureEdgeNetwork creates the edge's network if need be, and returns its
// subnets.
func ensureEdgeNetwork() ([]string, error) {
	if exec.Command("docker", "network", "inspect", edge.Network).Run() != nil {
		if out, err := exec.Command("docker", "network", "create", "--label", "serv-kun=edge", edge.Network).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("docker network create %s: %w\n%s", edge.Network, err, out)
		}
	}
	out, err := exec.Command("docker", "network", "inspect", "--format", "{{range .IPAM.Config}}{{.Subnet}} {{end}}", edge.Network).Output()
	if err != nil {
		return nil, fmt.Errorf("docker network inspect %s: %w", edge.Network, err)
	}
	subnets := strings.Fields(string(out))
	if len(subnets) == 0 {
		return nil, fmt.Errorf("the %s network has no subnet", edge.Network)
	}
	return subnets, nil
}

// stageEdgeConf writes conf beside the live one and has nginx check it.
func stageEdgeConf(conf string) error {
	p := stagingConfPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(conf), 0o644); err != nil {
		return err
	}
	out, err := exec.Command("docker", "run", "--rm", "--network", "none",
		"-v", filepath.Dir(p)+":/etc/nginx/serv-kun:ro", edge.Image,
		"nginx", "-t", "-q", "-c", "/etc/nginx/serv-kun/nginx.conf").CombinedOutput()
	if err != nil {
		return fmt.Errorf("the front proxy's new configuration doesn't pass nginx -t: %w\n%s", err, out)
	}
	return nil
}

// installEdge puts the staged configuration live and starts or reloads the
// edge on it.
func installEdge(conf string) error {
	live := edgeConfPath()
	if err := os.MkdirAll(filepath.Dir(live), 0o755); err != nil {
		return err
	}
	// The staged file was checked; renaming it over the live one is atomic,
	// and the edge mounts the directory, so it sees the new file.
	if err := os.Rename(stagingConfPath(), live); err != nil {
		if err := os.WriteFile(live, []byte(conf), 0o644); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(edge.Dir, "docker-compose.yml"), []byte(edge.ComposeFile()), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(edge.Dir, ".env"), nil, 0o644); err != nil {
		return err
	}
	if err := edgeProject().Run("up", "-d"); err != nil {
		return fmt.Errorf("start the front proxy: %w", err)
	}
	// up leaves a running edge alone when only its configuration changed. A
	// container that has only just started may not have written its PID yet.
	var out []byte
	var err error
	for i := 0; i < 10; i++ {
		if out, err = exec.Command("docker", "exec", edge.Container, "nginx", "-s", "reload").CombinedOutput(); err == nil {
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("reload the front proxy: %w\n%s", err, out)
}

// writeInPlace rewrites a file without replacing it: a stack's nginx mounts
// the edge's realip file by itself, and a mounted file that is replaced
// rather than rewritten keeps showing the old one.
func writeInPlace(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if old, ok := readFileIfExists(path); ok && string(old) == content {
		return nil
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func readFileIfExists(path string) ([]byte, bool) {
	data, err := os.ReadFile(path)
	return data, err == nil
}

// excludeFromGit keeps the override out of `git status` in a checkout,
// without touching the repository's .gitignore.
func excludeFromGit(dir, name string) {
	gitDir := filepath.Join(dir, ".git")
	if fi, err := os.Stat(gitDir); err != nil || !fi.IsDir() {
		return
	}
	p := filepath.Join(gitDir, "info", "exclude")
	line := "/" + name
	if data, err := os.ReadFile(p); err == nil {
		for _, l := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(l) == line {
				return
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "\n# serv-kun: how this server runs the stack (springboot edge)\n%s\n", line)
}

// ── Cloudflare's ranges ────────────────────────────────────────────────

// cloudflareRanges is the list the edge lets Cloudflare-only sites be reached
// from: the one built in, plus whatever Cloudflare publishes now. Never less
// than the built-in list — a fetch that came back short must not shut
// Cloudflare's servers out — and never more than Cloudflare's: a range it
// adds reaches the sites the next time this runs (the nightly update does).
func cloudflareRanges() []string {
	ranges := dns.CloudflareCIDRs()
	extra, err := fetchCloudflareRanges()
	if err == nil {
		_ = edge.SaveRanges(extra)
	} else {
		extra = edge.SavedRanges()
	}
	for _, r := range extra {
		if !contains(ranges, r) {
			ranges = append(ranges, r)
		}
	}
	return ranges
}

func fetchCloudflareRanges() ([]string, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	var all []string
	for _, url := range []string{"https://www.cloudflare.com/ips-v4", "https://www.cloudflare.com/ips-v6"} {
		resp, err := client.Get(url)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s: %s", url, resp.Status)
		}
		r, err := edge.ParseRanges(string(body))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", url, err)
		}
		all = append(all, r...)
	}
	return all, nil
}

// refreshEdge keeps the edge current, for the nightly update: its nginx image,
// and its list of Cloudflare's ranges — Cloudflare adds ranges now and then,
// and its servers in a range missing from the list would be turned away.
func refreshEdge() {
	sites, err := edge.LoadSites()
	if err != nil || len(sites) == 0 {
		return
	}
	unlock, err := lockEdge()
	defer unlock()
	if err != nil {
		return
	}
	// The proxy's compose file as this serv-kun writes it: an edge set up by
	// an older one keeps the image that was the standard then.
	composePath := filepath.Join(edge.Dir, "docker-compose.yml")
	if live, ok := readFileIfExists(composePath); ok && string(live) != edge.ComposeFile() {
		if err := os.WriteFile(composePath, []byte(edge.ComposeFile()), 0o644); err != nil {
			fmt.Printf("! %v\n", err)
		} else {
			fmt.Printf("\nMoving the front proxy to %s...\n", edge.Image)
		}
	}
	ep := edgeProject()
	if out, err := ep.Output("pull", "--quiet"); err != nil {
		fmt.Printf("! pull the front proxy's image: %v\n%s\n", err, out)
	}
	conf := edge.NginxConf(sites, cloudflareRanges())
	if live, ok := readFileIfExists(edgeConfPath()); ok && string(live) == conf {
		// Recreates the edge only when the pull brought a newer image.
		if out, err := ep.Output("up", "-d"); err != nil {
			fmt.Printf("! front proxy: %v\n%s\n", err, out)
		}
		return
	}
	fmt.Println("\nUpdating the front proxy's configuration...")
	if err := stageEdgeConf(conf); err != nil {
		fmt.Printf("! %v\n", err)
		return
	}
	if err := installEdge(conf); err != nil {
		fmt.Printf("! %v\n", err)
		return
	}
	fmt.Println("✓ Front proxy updated")
}

// ── Listing ────────────────────────────────────────────────────────────

func printEdgeSites() error {
	sites, err := edge.LoadSites()
	if err != nil {
		return err
	}
	if len(sites) == 0 {
		fmt.Println("No sites on a front proxy on this server.")
		return nil
	}
	state := "not running"
	if containerRunning(edge.Container) {
		state = "running"
	}
	fmt.Printf("Front proxy (%s): %s\n\n", edge.Container, state)
	for _, s := range sites {
		up := "nginx DOWN"
		if out, err := exec.Command("docker", "ps", "-q", "--filter", "network="+edge.Network,
			"--filter", "label=com.docker.compose.project="+s.Project).Output(); err == nil && len(strings.TrimSpace(string(out))) > 0 {
			up = "up"
		}
		traffic := "from anywhere"
		if s.CloudflareOnly {
			traffic = "Cloudflare only"
		}
		memory := "app memory unlimited"
		if s.Memory != "" {
			memory = "app ≤ " + s.Memory
		}
		fmt.Printf("  %-16s %-10s %-15s %-20s %s\n", s.Project, up, traffic, memory, strings.Join(s.Domains, ", "))
		fmt.Printf("  %-16s %s\n", "", s.Dir)
	}
	warnEdgeBudget(sites, true)
	return nil
}

// warnEdgeBudget sets the apps' limits against the server's memory: in full
// with summary, and otherwise only when something is wrong.
func warnEdgeBudget(sites []edge.Site, summary bool) {
	total, err := memTotal()
	if err != nil {
		return
	}
	b := edge.PlanBudget(total, sites)
	if !summary && b.Spare() >= 0 && len(b.Unlimited) == 0 {
		return
	}
	fmt.Printf("\nMemory: %s of app limits + about %s for the rest, of %s on this server.\n",
		humanBytes(b.Limits), humanBytes(b.Overhead), humanBytes(b.Total))
	for _, p := range b.Unlimited {
		fmt.Printf("! %s's app has no limit: it sizes itself to the whole server.\n", p)
	}
	if b.Spare() < 0 {
		each := edge.FitEach(total, len(sites))
		fmt.Printf("! The limits add up to %s more than the server has. Apps rarely all reach their limit at once,\n"+
			"  but if they do, the kernel stops one. To fit, give each app %s — in each stack's directory:\n"+
			"    sudo serv-kun springboot edge --memory %s\n"+
			"  — or give the server more memory.\n", humanBytes(-b.Spare()), edge.FormatMemory(each), edge.FormatMemory(each))
	}
}

func memTotal() (int64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			return kb << 10, err
		}
	}
	return 0, errors.New("no MemTotal in /proc/meminfo")
}

// runningServices is those of services that have a running container.
func runningServices(proj compose.Project, services []string) []string {
	out, err := proj.Stdout("ps", "--status", "running", "--services")
	if err != nil {
		return nil
	}
	up := strings.Fields(out)
	var running []string
	for _, s := range services {
		if contains(up, s) {
			running = append(running, s)
		}
	}
	return running
}

func containerRunning(name string) bool {
	out, err := exec.Command("docker", "inspect", "--format", "{{.State.Running}}", name).Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func containerExists(name string) bool {
	return exec.Command("docker", "inspect", name).Run() == nil
}

// prepareSharedServer, run by setup and import before they start the stack,
// keeps a new stack from colliding with the others on this server: it joins
// the front proxy when there is one, or always with alwaysEdge, and otherwise
// says what to do when another stack already has ports 80 and 443.
func prepareSharedServer(proj compose.Project, opts edgeOptions, alwaysEdge bool) error {
	p, err := absProject(proj)
	if err != nil {
		return err
	}
	base := p
	base.NoOverride = true
	cfg, err := composeConfig(base)
	if err != nil {
		return err
	}
	if err := checkStackClashes(p, cfg); err != nil {
		return err
	}
	sites, err := edge.LoadSites()
	if err != nil {
		return err
	}
	if len(sites) > 0 || containerExists(edge.Container) || alwaysEdge {
		if len(sites) > 0 {
			fmt.Println("This server's front proxy serves other sites — this stack goes behind it too.")
		}
		site, st, err := planEdgeSite(p, opts)
		if err != nil {
			return err
		}
		if err := joinEdge(site, st, false); err != nil {
			return err
		}
		fmt.Println()
		return nil
	}
	if taken := webPortsTakenBy(cfg.Name); taken != "" {
		return fmt.Errorf("ports 80 and 443 are taken (%s), and this stack's nginx needs them. To run more than one "+
			"site on this server, put the stack that has them behind a shared front proxy first — in its directory: "+
			"sudo serv-kun springboot edge — and run this setup again: it then joins the proxy too", taken)
	}
	return nil
}
