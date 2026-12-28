package edge

import (
	"strings"
	"testing"
)

var (
	kuniel = Site{Project: "kuniel", Dir: "/opt/kuniel", Domains: []string{"kuniel.com", "www.kuniel.com"}, CloudflareOnly: true, Memory: "1g"}
	open   = Site{Project: "splm_mis", Dir: "/opt/mis", Domains: []string{"mis.example.org"}, Memory: "768m"}
)

func TestNginxConfRoutesBySiteAndSource(t *testing.T) {
	conf := NginxConf([]Site{kuniel, open}, []string{"173.245.48.0/20", "2400:cb00::/32"})
	for _, want := range []string{
		// A Cloudflare-only site is routed for connections from Cloudflare...
		`"1:kuniel.com" site-kuniel:443;`,
		`"1:www.kuniel.com" site-kuniel:443;`,
		`"1:kuniel.com" site-kuniel;`,
		// ...and an open one for both.
		`"1:mis.example.org" site-splm-mis:443;`,
		`"0:mis.example.org" site-splm-mis:443;`,
		`"0:mis.example.org" site-splm-mis;`,
		"173.245.48.0/20 1;",
		"2400:cb00::/32 1;",
		"ssl_preread on;",
		"default 127.0.0.1:1;",
		"return 444;",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("config lacks %q", want)
		}
	}
	// The point of Cloudflare-only: no route for anyone else.
	for _, never := range []string{`"0:kuniel.com"`, `"0:www.kuniel.com"`} {
		if strings.Contains(conf, never) {
			t.Errorf("config routes %s, a Cloudflare-only site, for connections from elsewhere", never)
		}
	}
	if strings.Count(conf, "geo $from_cloudflare") != 2 {
		t.Error("stream and http each need their own geo block")
	}
}

func TestStackOverride(t *testing.T) {
	o := StackOverride(kuniel, "docker-compose.prod.yml", ".env.prod", "nginx", []string{"internal", Network}, "app")
	for _, want := range []string{
		"  nginx:\n    ports: !reset []\n",
		"      internal: {}\n",
		"      serv-kun-edge:\n        aliases:\n          - site-kuniel\n",
		"/etc/serv-kun/edge/stack-realip.conf:/etc/nginx/conf.d/serv-kun-edge.conf:ro",
		"  app:\n    mem_limit: 1g\n",
		"networks:\n  serv-kun-edge:\n    external: true\n",
		"-f docker-compose.prod.yml -f serv-kun.override.yml --env-file .env.prod",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("override lacks %q:\n%s", want, o)
		}
	}
	if strings.Count(o, "serv-kun-edge:\n") != 2 {
		t.Errorf("the edge network listed twice for nginx:\n%s", o)
	}

	// An open site's nginx must not be told to trust the edge: anyone can
	// reach it through the edge, CF-Connecting-IP and all.
	o = StackOverride(open, "docker-compose.prod.yml", ".env.prod", "nginx", []string{"default"}, "")
	if strings.Contains(o, RealIPFile) {
		t.Errorf("an open site trusts the edge:\n%s", o)
	}
	if strings.Contains(o, "mem_limit") {
		t.Errorf("a memory limit with no app service:\n%s", o)
	}
	if !strings.Contains(o, "      default: {}\n") {
		t.Errorf("nginx lost the default network the stack's file implied:\n%s", o)
	}
}

func TestMemory(t *testing.T) {
	for in, want := range map[string]int64{"768m": 768 << 20, "1g": 1 << 30, "2G": 2 << 30, " 1536m ": 1536 << 20} {
		got, err := ParseMemory(in)
		if err != nil || got != want {
			t.Errorf("ParseMemory(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"256m", "1.5g", "1024", "1gb", "", "-1g"} {
		if _, err := ParseMemory(bad); err == nil {
			t.Errorf("ParseMemory(%q) took it", bad)
		}
	}
	if FormatMemory(1<<30) != "1g" || FormatMemory(1536<<20) != "1536m" {
		t.Error("FormatMemory")
	}

	// The user's case: three apps on a 4 GB server (3814 MiB usable).
	const mastf = 3814 << 20
	each := FitEach(mastf, 3)
	if each%(64<<20) != 0 || each < MinMemory || each > 1<<30 {
		t.Errorf("FitEach(3814m, 3) = %s", FormatMemory(each))
	}
	b := PlanBudget(mastf, []Site{kuniel, open, {Project: "mastf", Memory: "1g"}})
	if b.Spare() >= 0 {
		t.Errorf("1g + 768m + 1g on 3814m should not fit with the overhead: spare %d", b.Spare())
	}
	ok := PlanBudget(mastf, []Site{{Memory: FormatMemory(each)}, {Memory: FormatMemory(each)}, {Memory: FormatMemory(each)}})
	if ok.Spare() < 0 {
		t.Errorf("three apps of FitEach don't fit: spare %d", ok.Spare())
	}
	if u := PlanBudget(mastf, []Site{{Project: "x"}}).Unlimited; len(u) != 1 {
		t.Errorf("an app with no limit isn't reported: %v", u)
	}
}

func TestParseRanges(t *testing.T) {
	r, err := ParseRanges("173.245.48.0/20\n103.21.244.0/22\n\n2400:cb00::/32\n")
	if err != nil || len(r) != 3 {
		t.Fatalf("ParseRanges = %v, %v", r, err)
	}
	// An error page, or a captive portal's, must never become the allowlist.
	for _, bad := range []string{"<html>blocked</html>", "", "173.245.48.0/20\nallow all"} {
		if _, err := ParseRanges(bad); err == nil {
			t.Errorf("ParseRanges(%q) took it", bad)
		}
	}
}

func TestRegistry(t *testing.T) {
	Dir = t.TempDir()
	if s, err := LoadSites(); err != nil || len(s) != 0 {
		t.Fatalf("LoadSites on nothing = %v, %v", s, err)
	}
	for _, s := range []Site{open, kuniel} {
		if err := SaveSite(s); err != nil {
			t.Fatal(err)
		}
	}
	sites, err := LoadSites()
	if err != nil || len(sites) != 2 || sites[0].Project != "kuniel" || !sites[0].CloudflareOnly {
		t.Fatalf("LoadSites = %+v, %v", sites, err)
	}
	if o, ok := Owner(sites, "WWW.kuniel.com", "splm_mis"); !ok || o.Project != "kuniel" {
		t.Error("Owner must find a domain another site serves, whatever its case")
	}
	if _, ok := Owner(sites, "kuniel.com", "kuniel"); ok {
		t.Error("a site doesn't clash with itself")
	}
	moved := kuniel
	moved.Memory = "768m"
	if r := Replace(sites, moved); len(r) != 2 || r[0].Memory != "768m" {
		t.Errorf("Replace = %+v", r)
	}
	if err := RemoveSite("kuniel"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSite("kuniel"); err != nil {
		t.Error("removing twice must be harmless")
	}
	if sites, _ := LoadSites(); len(sites) != 1 {
		t.Errorf("after RemoveSite: %+v", sites)
	}
}

func TestValidDomain(t *testing.T) {
	for _, d := range []string{"kuniel.com", "www.kuniel.com", "a-b.example.co.uk"} {
		if !ValidDomain(d) {
			t.Errorf("ValidDomain(%q) = false", d)
		}
	}
	// Anything else ends up inside a quoted nginx map key.
	for _, d := range []string{"localhost", `x.com"; return 200; "`, "Kuniel.com", "-x.com", "x..com", "*.kuniel.com"} {
		if ValidDomain(d) {
			t.Errorf("ValidDomain(%q) = true", d)
		}
	}
}
