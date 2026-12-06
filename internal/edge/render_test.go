package edge_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ArjunRachithcf/homeward/internal/edge"
	"github.com/ArjunRachithcf/homeward/internal/testenv"
)

var update = flag.Bool("update", false, "write the golden renders anew")

// thePrimary is the edge on a primary right after first-time setup's first half: one mesh address, the household's
// port, the wildcard certificate from the agent's sealed credentials, and Admin.
func thePrimary() edge.Config {
	return edge.Config{
		AdminSocket:  "/run/homeward-edge/admin.sock",
		Storage:      "/var/lib/homeward-edge",
		Listen:       []netip.Addr{netip.MustParseAddr("100.88.7.186")},
		Port:         443,
		Certificates: []edge.Certificate{{Domain: "example.test", CertFile: "/run/credentials/homeward-edge.service/tls-example.test.crt", KeyFile: "/run/credentials/homeward-edge.service/tls-example.test.key"}},
		Admin:        &edge.Site{Name: "admin.example.test", Upstream: "/run/homeward-admin.sock"},
	}
}

// Golden renders: what the agent loads into the edge is compared byte for byte with a committed baseline. A
// deliberate change runs `go test ./internal/edge -update` and explains the diff.
func TestTheEdgesConfigurationIsItsGoldenRender(t *testing.T) {
	testenv.Isolate(t)
	twoAddresses := thePrimary()
	twoAddresses.Listen = append(twoAddresses.Listen, netip.MustParseAddr("fd7a:115c:a1e0::1"))
	twoAddresses.Port = 9443
	for name, c := range map[string]edge.Config{
		"primary":          thePrimary(),
		"with-sign-in":     withSignIn(),
		"guarded-app":      withAGuardedApp(),
		"both-apps":        withBothApps(),
		"sign-in-listener": withTheSignInListener(),
		"with-home":        withHome(),
		"sign-in-time":     withTheSignInTime(),
		"mail-address":     withTheMailAddress(),
		"cloud-port-two":   twoAddresses,
		"before-the-cert": {AdminSocket: "/run/homeward-edge/admin.sock", Storage: "/var/lib/homeward-edge",
			Listen: []netip.Addr{netip.MustParseAddr("100.88.7.186")}, Port: 443},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := edge.Render(c)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", "golden", name+".json")
			if *update {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update to write it)", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("the render differs from %s:\n%s", path, got)
			}
		})
	}
}

// No private key is readable through the edge (#78): autosave is off, and certificates are loaded from files, never
// inline, so the admin API's GET /config/ never shows a key.
func TestTheEdgeNeverHoldsAKeyInItsConfiguration(t *testing.T) {
	testenv.Isolate(t)
	b, err := edge.Render(thePrimary())
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Admin struct {
			Listen string
			Config struct{ Persist *bool }
		}
		Apps struct {
			TLS struct {
				Certificates map[string]json.RawMessage
			}
		}
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	if p := c.Admin.Config.Persist; p == nil || *p {
		t.Errorf("admin.config.persist = %v, want false: Caddy would autosave the configuration", p)
	}
	if !strings.HasPrefix(c.Admin.Listen, "unix//run/homeward-edge/") {
		t.Errorf("the admin API listens on %q, want a Unix socket in the edge's own directory", c.Admin.Listen)
	}
	for loader := range c.Apps.TLS.Certificates {
		if loader != "load_files" {
			t.Errorf("certificates loaded with %s, want load_files only", loader)
		}
	}
	for _, bad := range []string{"load_pem", "PRIVATE KEY", "BEGIN", "automate", "acme"} {
		if bytes.Contains(b, []byte(bad)) {
			t.Errorf("the configuration holds %q", bad)
		}
	}
}

// The edge listens on the node's mesh addresses only, at the household's port, and never on the LAN or every
// address. A name that isn't on this node gets 421, so a browser that reused a connection opens a new one (#81).
func TestTheEdgeListensOnTheMeshOnlyAndAnswersOtherNames421(t *testing.T) {
	testenv.Isolate(t)
	c := thePrimary()
	c.Port = 9443
	b, err := edge.Render(c)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Listen []string
					Routes []struct {
						Match  []map[string][]string
						Handle []map[string]any
					}
					AutomaticHTTPS struct{ Disable bool } `json:"automatic_https"`
					Protocols      []string
				}
			}
		}
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Apps.HTTP.Servers) != 2 {
		t.Fatalf("servers: %v, want the mesh listener and its port 80, which only redirects", cfg.Apps.HTTP.Servers)
	}
	s := cfg.Apps.HTTP.Servers["mesh"]
	if len(s.Listen) != 1 || s.Listen[0] != "100.88.7.186:9443" {
		t.Errorf("listens on %v, want 100.88.7.186:9443 only", s.Listen)
	}
	if !s.AutomaticHTTPS.Disable {
		t.Error("Caddy's automatic HTTPS is on: it would manage certificates of its own")
	}
	if strings.Join(s.Protocols, ",") != "h1,h2" {
		t.Errorf("protocols %v, want h1 and h2 (no UDP listener for HTTP/3: the mesh policies are TCP)", s.Protocols)
	}
	last := s.Routes[len(s.Routes)-1]
	if len(last.Match) != 0 || len(last.Handle) != 1 || last.Handle[0]["handler"] != "static_response" || last.Handle[0]["status_code"] != float64(421) {
		t.Errorf("the last route is %+v, want a catch-all 421", last)
	}
	if hosts := s.Routes[0].Match[0]["host"]; len(hosts) != 1 || hosts[0] != "admin.example.test" {
		t.Errorf("the first route matches %v, want Admin's name", hosts)
	}

	for _, bad := range []edge.Config{
		{Port: 443},
		{Listen: []netip.Addr{netip.MustParseAddr("0.0.0.0")}, Port: 443},
		{Listen: []netip.Addr{netip.MustParseAddr("192.168.1.20")}, Port: 0},
		{Listen: []netip.Addr{netip.MustParseAddr("100.88.7.186")}, Port: 80}, // port 80 only redirects
	} {
		bad.AdminSocket, bad.Storage = "/run/homeward-edge/admin.sock", "/var/lib/homeward-edge"
		if _, err := edge.Render(bad); err == nil {
			t.Errorf("rendered %+v, want it refused", bad)
		}
	}
}

// Before the certificate exists the edge listens nowhere: a server without TLS would answer plain HTTP on the
// household's port.
func TestTheEdgeListensNowhereWithoutACertificate(t *testing.T) {
	testenv.Isolate(t)
	c := thePrimary()
	c.Certificates = nil
	b, err := edge.Render(c)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(`"listen": [`)) || bytes.Contains(b, []byte("servers")) {
		t.Errorf("the edge listens without a certificate:\n%s", b)
	}
}

// The sign-in, auth.<main domain>, on the primary: proxied to the identity provider at its fixed address on the
// sign-in network, after Authentik's first-admin flow is refused outright, its page and its executor API alike (#84).
// The provider makes that flow apply to nobody; the edge never even passes it on.
func TestTheSignInIsServedWithTheFirstAdminFlowCutOff(t *testing.T) {
	testenv.Isolate(t)
	c := thePrimary()
	c.SignIn = &edge.Site{Name: "auth.example.test", Dial: "172.31.250.10:9000"}
	b, err := edge.Render(c)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []struct {
						Match  []map[string][]string
						Handle []struct {
							Handler string
							Routes  []struct {
								Match  []map[string][]string
								Handle []map[string]any
							}
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	var signIn *struct {
		Match  []map[string][]string
		Handle []map[string]any
	}
	for _, r := range cfg.Apps.HTTP.Servers["mesh"].Routes {
		// Its HSTS and Secure cookies first (#64), then the subroute.
		if len(r.Match) == 1 && strings.Join(r.Match[0]["host"], ",") == "auth.example.test" && len(r.Handle) == 2 &&
			r.Handle[0].Handler == "headers" && r.Handle[1].Handler == "subroute" {
			subs := r.Handle[1].Routes
			if len(subs) != 3 {
				t.Fatalf("the sign-in's subroutes: %+v", subs)
			}
			paths := strings.Join(subs[0].Match[0]["path"], " ")
			for _, p := range []string{"/if/flow/initial-setup/*", "/api/v3/flows/executor/initial-setup/*", "/api/v3/flows/instances/initial-setup/*"} {
				if !strings.Contains(paths, p) {
					t.Errorf("the first refused paths %q miss %s", paths, p)
				}
			}
			if subs[0].Handle[0]["handler"] != "static_response" || subs[0].Handle[0]["status_code"] != float64(403) {
				t.Errorf("the first-admin paths are answered with %v, want 403", subs[0].Handle[0])
			}
			// The embedded outpost's paths, without the client's credentials (#273).
			if p := strings.Join(subs[1].Match[0]["path"], " "); p != "/outpost.goauthentik.io/*" ||
				fmt.Sprint(subs[1].Handle[0]["headers"]) != "map[request:map[delete:[Authorization Proxy-Authorization]]]" {
				t.Errorf("the outpost's paths %q are answered with %v, want no credentials", p, subs[1].Handle[0])
			}
			signIn = &subs[2]
		}
	}
	if signIn == nil {
		t.Fatalf("no route for the sign-in:\n%s", b)
	}
	if signIn.Handle[0]["handler"] != "reverse_proxy" || !strings.Contains(string(b), `"dial": "172.31.250.10:9000"`) {
		t.Errorf("the sign-in proxies with %v", signIn.Handle[0])
	}
	if bad := c; true {
		bad.SignIn = &edge.Site{Name: "auth.example.test", Dial: "10.0.0.1"}
		if _, err := edge.Render(bad); err == nil {
			t.Error("rendered a sign-in without a port to dial")
		}
	}
}

// withSignIn is the primary once the household account is set up: the sign-in beside Admin.
func withSignIn() edge.Config {
	c := thePrimary()
	c.SignIn = &edge.Site{Name: "auth.example.test", Dial: "172.31.250.10:9000"}
	return c
}

// withHome is the primary once Home can sign people in (#21): Home's site beside Admin and the sign-in, to Home's own
// socket, which only the edge may open.
func withHome() edge.Config {
	c := withSignIn()
	c.Home = &edge.Site{Name: "home.example.test", Upstream: "/run/homeward-home.sock"}
	return c
}

// withAGuardedApp is the primary with the sign-in and one guarded app, BentoPDF at pdf.example.test, on its one upstream.
func withAGuardedApp() edge.Config {
	c := withSignIn()
	c.Apps = []edge.App{{Name: "pdf.example.test", Dial: "172.31.240.2:8080", Guard: edge.AuthentikGuard("172.31.250.10:9000")}}
	return c
}

// withBothApps is the primary with a guarded app and one that signs people in itself (#20), Mealie at
// recipes.example.test.
func withBothApps() edge.Config {
	c := withAGuardedApp()
	c.Apps = append(c.Apps, edge.App{Name: "recipes.example.test", Dial: "172.31.240.34:9000", SignsIn: true,
		Refused: []string{"/api/auth/token", "PUT /api/users", "POST /api/users/register"}})
	return c
}

// steps are the handlers of one name's site, in order, each with its upstream, whether it is the guard, and its match.
func steps(t *testing.T, b []byte, name string) []string {
	t.Helper()
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []struct {
						Match  []struct{ Host []string }
						Handle []struct {
							Handler string
							Routes  []struct {
								Match  []map[string]any
								Handle []map[string]any
							}
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range c.Apps.HTTP.Servers["mesh"].Routes {
		if len(r.Match) == 0 || len(r.Match[0].Host) == 0 || r.Match[0].Host[0] != name {
			continue
		}
		for _, sub := range r.Handle[len(r.Handle)-1].Routes { // after the headers every name gets (HSTS, Secure cookies)
			for _, h := range sub.Handle {
				step := h["handler"].(string)
				if ups, ok := h["upstreams"].([]any); ok {
					step += " " + ups[0].(map[string]any)["dial"].(string)
				}
				if _, ok := h["rewrite"]; ok {
					step += " (the guard)"
				}
				if len(sub.Match) > 0 {
					step += " if " + fmt_(sub.Match)
				}
				out = append(out, step)
			}
		}
	}
	return out
}

// An app that signs people in itself (#20) is served without a guard, but like a guarded app the client's identity
// headers are stripped first (no app should ever trust one from a client), and no cookie it sets reaches a whole
// household domain (#83). Its own other ways to sign in (Mealie's password, which its default admin has) are refused
// before anything else. An app that is neither guarded nor signs people in itself is never served.
func TestANativeAppsSiteHasNoGuardAndStillStripsIdentity(t *testing.T) {
	testenv.Isolate(t)
	b, err := edge.Render(withBothApps())
	if err != nil {
		t.Fatal(err)
	}
	got := steps(t, b, "recipes.example.test")
	want := []string{"static_response if [{not:[{method:[GET,HEAD,POST,PUT,PATCH,DELETE,OPTIONS]}]}]",
		"static_response if [{path:[/api/auth/token,/api/auth/token/*]}]",
		"static_response if [{method:[POST],path:[/api/users/register,/api/users/register/*]}]",
		"static_response if [{method:[PUT],path:[/api/users,/api/users/*]}]",
		"headers", "headers", "reverse_proxy 172.31.240.34:9000"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the native app's site:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if g := steps(t, b, "pdf.example.test"); len(g) != 5 {
		t.Errorf("the guarded app's site beside it: %v", g)
	}
	site := siteOf(t, b, "recipes.example.test")
	for _, want := range []string{`"X-Authentik-*"`, `"Remote-*"`, `"Set-Cookie"`, `domain\\s*=`} {
		if !bytes.Contains(site, []byte(want)) {
			t.Errorf("the native app's site lacks %s", want)
		}
	}
	for _, bad := range []edge.App{{Name: "recipes.example.test", Dial: "172.31.240.34:9000"},
		{Name: "recipes.example.test", Dial: "172.31.240.34:9000", SignsIn: true, Guard: edge.AuthentikGuard("172.31.250.10:9000")},
		{Name: "recipes.example.test", Dial: "nowhere", SignsIn: true}, {Dial: "172.31.240.34:9000", SignsIn: true},
		{Name: "recipes.example.test", Dial: "172.31.240.34:9000", SignsIn: true, Refused: []string{"/"}},
		{Name: "recipes.example.test", Dial: "172.31.240.34:9000", SignsIn: true, Refused: []string{"/api/*"}},
		{Name: "recipes.example.test", Dial: "172.31.240.34:9000", SignsIn: true, Refused: []string{"PROPFIND /x"}},
		{Name: "recipes.example.test", Dial: "172.31.240.34:9000", SignsIn: true, Refused: []string{"put /x"}},
		{Name: "recipes.example.test", Dial: "172.31.240.34:9000", SignsIn: true, Refused: []string{"PUT /"}},
		{Name: "recipes.example.test", Dial: "172.31.240.34:9000", SignsIn: true, Refused: []string{"PUT  /x"}},
		{Name: "pdf.example.test", Dial: "172.31.240.2:8080", Guard: edge.AuthentikGuard("172.31.250.10:9000"), Refused: []string{"/x"}}} {
		c := withSignIn()
		c.Apps = []edge.App{bad}
		if _, err := edge.Render(c); err == nil {
			t.Errorf("rendered %+v", bad)
		}
	}
}

// A guarded app's site (#19): the client's identity headers are stripped before anything else; the provider's own
// paths go to the provider; every other request asks the guard first, and only a 2xx answer lets it on to the app, with
// the identity the guard names. The guard's own cookie never reaches the app.
func TestAGuardedAppsSiteAsksTheGuardFirst(t *testing.T) {
	testenv.Isolate(t)
	b, err := edge.Render(withAGuardedApp())
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []struct {
						Match  []struct{ Host []string }
						Handle []struct {
							Handler string
							Routes  []struct {
								Match  []map[string]any
								Handle []map[string]any
							}
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, r := range c.Apps.HTTP.Servers["mesh"].Routes {
		if len(r.Match) == 0 || len(r.Match[0].Host) == 0 || r.Match[0].Host[0] != "pdf.example.test" {
			continue
		}
		h := r.Handle[len(r.Handle)-1] // after the headers every name gets (HSTS, Secure cookies)
		for _, sub := range h.Routes {
			for _, h := range sub.Handle {
				step := h["handler"].(string)
				if ups, ok := h["upstreams"].([]any); ok {
					step += " " + ups[0].(map[string]any)["dial"].(string)
				}
				if _, ok := h["rewrite"]; ok {
					step += " (the guard)"
				}
				if len(sub.Match) > 0 {
					step += " if " + fmt_(sub.Match)
				}
				steps = append(steps, step)
			}
		}
	}
	want := []string{
		"headers",
		"reverse_proxy 172.31.250.10:9000 if [{path:[/outpost.goauthentik.io/*]}]",
		"reverse_proxy 172.31.250.10:9000 (the guard)",
		"headers",
		"reverse_proxy 172.31.240.2:8080",
	}
	if strings.Join(steps, "\n") != strings.Join(want, "\n") {
		t.Errorf("the guarded app's site:\n%s\nwant\n%s", strings.Join(steps, "\n"), strings.Join(want, "\n"))
	}
	for _, h := range []string{"X-Authentik-*", "Remote-*", "X-Remote-*", "X-Forwarded-User", "X-Forwarded-Email", "X-Forwarded-Preferred-Username"} {
		if !strings.Contains(string(b), `"`+h+`"`) {
			t.Errorf("the site doesn't strip %s", h)
		}
	}
	// The provider's own headers set nothing for the app: only the identity contract's (#236). Authentik's role comes
	// from its own role header, matched exactly; its groups' names are never read (review round 1).
	if bytes.Contains(b, []byte(`"set":{"X-Authentik`)) || !strings.Contains(string(b), `"X-HomersLab-Role": [`) {
		t.Error("the guard's answer reaches the app as the provider's own headers")
	}
	if site := string(siteOf(t, b, "pdf.example.test")); strings.Contains(site, "X-Authentik-Groups") || strings.Contains(site, "vars_regexp") ||
		!strings.Contains(site, `"{http.reverse_proxy.header.X-Authentik-Homerslab-Role}": [`) {
		t.Error("Authentik's guard reads the role from the groups' names, not its role header")
	}
	// An app without its guard, or a guard without its provider, or one whose answer says nobody's id, name, groups or
	// how they're separated, isn't rendered.
	for _, g := range []func(*edge.Guard){func(g *edge.Guard) { g.Person = "" }, func(g *edge.Guard) { g.Name = "" }, func(g *edge.Guard) { g.Username = "" },
		func(g *edge.Guard) { g.Groups = "" }, func(g *edge.Guard) { g.GroupSep = "" }, func(g *edge.Guard) { g.GroupSep = ", " },
		func(g *edge.Guard) { g.Role = "X-Role" }} { // a role both ways
		guard := edge.KanidmGuard("172.31.250.10:9000")
		g(guard)
		c := withSignIn()
		c.Apps = []edge.App{{Name: "pdf.example.test", Dial: "172.31.240.2:8080", Guard: guard}}
		if _, err := edge.Render(c); err == nil {
			t.Errorf("rendered the guard %+v", guard)
		}
	}
	for _, bad := range []edge.App{{Name: "pdf.example.test", Dial: "172.31.240.2:8080"}, {Name: "pdf.example.test", Dial: "172.31.240.2:8080", Guard: &edge.Guard{}},
		{Name: "pdf.example.test", Dial: "nowhere", Guard: edge.AuthentikGuard("172.31.250.10:9000")}, {Dial: "172.31.240.2:8080", Guard: edge.AuthentikGuard("172.31.250.10:9000")}} {
		c := withSignIn()
		c.Apps = []edge.App{bad}
		if _, err := edge.Render(c); err == nil {
			t.Errorf("rendered %+v", bad)
		}
	}
}

// HTTPS only, once the certificate exists (#64): port 80 answers every name the edge serves with a redirect to HTTPS
// on the same name, at the household's port, and proxies nothing; any other name gets 421. Each name it serves has
// HSTS for a year, without includeSubDomains or preload, and every cookie it passes on is Secure.
func TestPort80OnlyRedirectsAndEveryNameHasHSTSAndSecureCookies(t *testing.T) {
	testenv.Isolate(t)
	type handler struct {
		Handler    string              `json:"handler"`
		StatusCode any                 `json:"status_code"`
		Headers    map[string][]string `json:"headers"`
		Response   *struct {
			Set     map[string][]string `json:"set"`
			Replace map[string][]struct {
				SearchRegexp string `json:"search_regexp"`
				Replace      string `json:"replace"`
			} `json:"replace"`
			Deferred bool `json:"deferred"`
		} `json:"response"`
	}
	type server struct {
		Listen []string
		Routes []struct {
			Match  []map[string][]string
			Handle []handler
		}
		TLS []any `json:"tls_connection_policies"`
	}
	for port, location := range map[int]string{443: "https://admin.example.test{http.request.uri}", 9443: "https://admin.example.test:9443{http.request.uri}"} {
		c := thePrimary()
		c.Port = port
		b, err := edge.Render(c)
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Apps struct {
				HTTP struct{ Servers map[string]server }
			}
		}
		if err := json.Unmarshal(b, &cfg); err != nil {
			t.Fatal(err)
		}
		plain, ok := cfg.Apps.HTTP.Servers["redirect"]
		if !ok || len(plain.Listen) != 1 || plain.Listen[0] != "100.88.7.186:80" || plain.TLS != nil {
			t.Fatalf("port %d: the plain server is %+v, want one on the mesh address's port 80, without TLS", port, plain)
		}
		for _, r := range plain.Routes {
			for _, h := range r.Handle {
				if h.Handler != "static_response" {
					t.Errorf("port %d: port 80 has a %s handler: it only redirects", port, h.Handler)
				}
			}
		}
		first := plain.Routes[0]
		if hosts := first.Match[0]["host"]; len(hosts) != 1 || hosts[0] != "admin.example.test" || strings.Join(first.Match[0]["path"], " ") != "/*" ||
			first.Handle[0].StatusCode != float64(308) || strings.Join(first.Handle[0].Headers["Location"], "") != location {
			t.Errorf("port %d: port 80's first route is %+v, want Admin's name redirected to %s", port, first, location)
		}
		if last := plain.Routes[len(plain.Routes)-1]; len(last.Match) != 0 || last.Handle[0].StatusCode != float64(421) {
			t.Errorf("port %d: port 80's last route is %+v, want a catch-all 421", port, last)
		}

		admin := cfg.Apps.HTTP.Servers["mesh"].Routes[0]
		h := admin.Handle[0]
		if h.Handler != "headers" || h.Response == nil || !h.Response.Deferred {
			t.Fatalf("port %d: Admin's route starts with %+v, want the headers set as the answer is written", port, h)
		}
		if sts := h.Response.Set["Strict-Transport-Security"]; len(sts) != 1 || sts[0] != "max-age=31536000" {
			t.Errorf("port %d: HSTS is %v, want max-age=31536000 only", port, sts)
		}
		if len(h.Response.Replace["Set-Cookie"]) == 0 {
			t.Errorf("port %d: Admin's cookies aren't made Secure", port)
		}
		if catchAll := cfg.Apps.HTTP.Servers["mesh"].Routes[len(cfg.Apps.HTTP.Servers["mesh"].Routes)-1]; len(catchAll.Handle) != 1 {
			t.Errorf("port %d: the catch-all has %+v, want its 421 alone, no HSTS for names that aren't Homeward's here", port, catchAll.Handle)
		}
	}
}

// siteOf is one name's route in a render, as JSON.
func siteOf(t *testing.T, b []byte, name string) []byte {
	t.Helper()
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []json.RawMessage
				}
			}
		}
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	for _, r := range c.Apps.HTTP.Servers["mesh"].Routes {
		var m struct{ Match []struct{ Host []string } }
		_ = json.Unmarshal(r, &m)
		if len(m.Match) > 0 && len(m.Match[0].Host) > 0 && m.Match[0].Host[0] == name {
			return r
		}
	}
	return nil
}

func fmt_(m []map[string]any) string {
	b, _ := json.Marshal(m)
	return strings.NewReplacer(`"`, "").Replace(string(b))
}

func withTheSignInListener() edge.Config {
	c := withAGuardedApp()
	c.SignInListen = netip.MustParseAddr("172.31.255.241")
	return c
}

// The sign-in listener (ADR 0020, #19): apps reach the sign-in at an address of its own, on the household's port, and
// it carries the sign-in's route only. A handshake for any other name finds no certificate; another Host gets 421.
func TestTheSignInListenerCarriesTheSignInsRouteOnly(t *testing.T) {
	testenv.Isolate(t)
	withEverySite := withTheSignInListener()
	withEverySite.Home = withHome().Home // Home is people's, on the mesh; never an app's way in (#21)
	b, err := edge.Render(withEverySite)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Listen   []string `json:"listen"`
					Policies []struct {
						Match struct {
							SNI []string `json:"sni"`
						} `json:"match"`
					} `json:"tls_connection_policies"`
					Routes []map[string]any `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	s, ok := cfg.Apps.HTTP.Servers["sign-in"]
	if !ok || !reflect.DeepEqual(s.Listen, []string{"172.31.255.241:443"}) || len(s.Policies) != 1 ||
		!reflect.DeepEqual(s.Policies[0].Match.SNI, []string{"auth.example.test"}) || len(s.Routes) != 2 {
		t.Fatalf("the sign-in listener: %+v", s)
	}
	route, _ := json.Marshal(s.Routes)
	for _, want := range []string{`"host":["auth.example.test"]`, `"dial":"172.31.250.10:9000"`, `"/if/flow/initial-setup"`, `"status_code":421`} {
		if !strings.Contains(string(route), want) {
			t.Errorf("the sign-in listener's routes lack %s: %s", want, route)
		}
	}
	for _, bad := range []string{"admin.example.test", "pdf.example.test", "home.example.test", "unix/"} {
		if strings.Contains(string(route), bad) {
			t.Errorf("the sign-in listener carries %s: %s", bad, route)
		}
	}
	if !slices.Contains(cfg.Apps.HTTP.Servers["mesh"].Listen, "100.88.7.186:443") || slices.Contains(cfg.Apps.HTTP.Servers["mesh"].Listen, "172.31.255.241:443") {
		t.Errorf("the mesh listener: %+v", cfg.Apps.HTTP.Servers["mesh"].Listen)
	}
	// Without the sign-in on this node, a mesh address, or loopback: no listener.
	for name, c := range map[string]edge.Config{
		"no sign-in":     func() edge.Config { c := withTheSignInListener(); c.SignIn = nil; return c }(),
		"a mesh address": func() edge.Config { c := withTheSignInListener(); c.SignInListen = c.Listen[0]; return c }(),
		"no certificate for its name": func() edge.Config {
			c := withTheSignInListener()
			c.SignIn = &edge.Site{Name: "auth.home.example.test", Dial: c.SignIn.Dial}
			return c
		}(),
		"loopback": func() edge.Config {
			c := withTheSignInListener()
			c.SignInListen = netip.MustParseAddr("127.0.0.1")
			return c
		}(),
	} {
		if _, err := edge.Render(c); err == nil {
			t.Errorf("%s: rendered", name)
		}
	}
}

// The edge's rule for cookies, as Caddy runs it on each Set-Cookie value: Secure, once, whatever the upstream sent.
func TestEveryCookieThroughTheEdgeIsSecure(t *testing.T) {
	testenv.Isolate(t)
	for in, want := range map[string]string{
		"a=1":                        "a=1; Secure",
		"a=1; Path=/; HttpOnly":      "a=1; Path=/; HttpOnly; Secure",
		"a=1; Secure":                "a=1; Secure",
		"a=1; secure; Path=/":        "a=1; Path=/; Secure",
		"a=1;Secure;HttpOnly":        "a=1;HttpOnly; Secure",
		"a=1; SECURE ; SameSite=Lax": "a=1; SameSite=Lax; Secure",
		"secure=1; Path=/":           "secure=1; Path=/; Secure",
	} {
		if got := edge.SecureCookie(in); got != want {
			t.Errorf("%q through the edge: %q, want %q", in, got, want)
		}
	}
}

// Every name the edge serves deletes every header under Homeward's prefix a client sends (#236), before anything
// answers it: Admin, Home, the sign-in (on the sign-in listener too) and every app. Caddy compares a name by its prefix
// as Go's server spells it, and an app behind CGI, WSGI or PHP reads an underscore as a dash, so each spelling is there;
// an app's site deletes every provider's identity headers in each spelling too.
func TestEverySiteDeletesHomersLabsOwnHeaders(t *testing.T) {
	testenv.Isolate(t)
	every := withTheSignInListener()
	every.Home = &edge.Site{Name: "home.example.test", Upstream: "/run/homeward-home.sock"}
	every.Apps = withBothApps().Apps
	b, err := edge.Render(every)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []struct {
						Match  []struct{ Host []string }
						Handle []struct {
							Handler string
							Request struct{ Delete []string }
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	own := []string{"X-Homerslab-*", "X-Homerslab.*", "X-Homerslab_*", "X.homerslab-*", "X.homerslab.*", "X.homerslab_*", "X_homerslab-*",
		"X_homerslab.*", "X_homerslab_*"}
	sites := 0
	for name, srv := range c.Apps.HTTP.Servers {
		if name == "redirect" {
			continue // proxies nothing
		}
		for _, r := range srv.Routes {
			if len(r.Match) == 0 {
				continue // 421
			}
			sites++
			if first := r.Handle[0]; first.Handler != "headers" || !reflect.DeepEqual(first.Request.Delete, own) {
				t.Errorf("%s on %s deletes %v first, want %v", r.Match[0].Host, name, first.Request.Delete, own)
			}
		}
	}
	if sites != 6 { // Admin, Home, the sign-in, two apps; the sign-in again on its listener
		t.Errorf("%d sites", sites)
	}
	for _, app := range []string{"pdf.example.test", "recipes.example.test"} {
		site := string(siteOf(t, b, app))
		for _, h := range []string{"X-Authentik-*", "X_authentik_*", "X-Auth-Request-*", "X_auth_request_*", "X-Forwarded-User",
			"X_forwarded_user", "X-Forwarded_user", "X_forwarded-User", "X.forwarded.user", "Remote-*", "Remote_*", "Remote.*"} {
			if !strings.Contains(site, `"`+h+`"`) {
				t.Errorf("%s doesn't delete %s", app, h)
			}
		}
	}
}

// withTheSignInTime is the primary with two guarded apps: BentoPDF, which doesn't ask when someone signed in, and
// Philobiblos at books.example.test, whose manifest asks for it (identity.authTime, homerslab-v2; #253).
func withTheSignInTime() edge.Config {
	c := withAGuardedApp()
	c.Apps = append(c.Apps, edge.App{Name: "books.example.test", Dial: "172.31.240.18:8080", Guard: edge.AuthentikGuard("172.31.250.10:9000"), AuthTime: true})
	return c
}

// The sign-in time (#253): only an app that asks is told, and only from the guard's own answer, one value of digits;
// the client's own X-HomersLab-Auth-Time is deleted first on every name, as every X-HomersLab-* header. A guard that
// names no sign-in time (oauth2-proxy's answer has none) tells nobody. The request matrix checks it in Caddy itself.
func TestOnlyAnAppThatAsksIsToldWhenThePersonSignedIn(t *testing.T) {
	testenv.Isolate(t)
	b, err := edge.Render(withTheSignInTime())
	if err != nil {
		t.Fatal(err)
	}
	from := "{http.reverse_proxy.header." + edge.AuthentikGuard("").AuthTime + "}"
	if edge.AuthentikGuard("").AuthTime == "" || edge.KanidmGuard("").AuthTime != "" {
		t.Fatalf("Authentik's guard names the sign-in time in %q, Kanidm's in %q", edge.AuthentikGuard("").AuthTime, edge.KanidmGuard("").AuthTime)
	}
	books := string(siteOf(t, b, "books.example.test"))
	set := fmt.Sprintf(`{"handler":"headers","request":{"set":{%q:[%q]}}}`, edge.AuthTimeHeader, from)
	only := fmt.Sprintf(`"match":[{"vars_regexp":{%q:{"pattern":%q}}}]`, from, edge.UnixSeconds)
	compact := func(s string) string {
		var buf bytes.Buffer
		_ = json.Compact(&buf, []byte(s))
		return buf.String()
	}
	if c := compact(books); strings.Count(c, edge.AuthTimeHeader) != 1 || !strings.Contains(c, `{"handle":[`+set+"],"+only+"}") {
		t.Errorf("the app that asks: its site sets %s other than from the guard's one value of digits:\n%s", edge.AuthTimeHeader, books)
	}
	if pdf := string(siteOf(t, b, "pdf.example.test")); strings.Contains(pdf, "Auth-Time") {
		t.Errorf("the app that doesn't ask: its site names the sign-in time:\n%s", pdf)
	}
	// The client's own: deleted on every name, under Homeward's prefix, before anything else.
	if !strings.Contains(books, `"X-Homerslab-*"`) || !strings.Contains(string(siteOf(t, b, "pdf.example.test")), `"X-Homerslab-*"`) {
		t.Error("a site doesn't delete the client's X-HomersLab-* headers")
	}
	// Kanidm's guard names none: the app that asks is told nothing, never something else.
	kanidm := withTheSignInTime()
	kanidm.Apps[1].Guard = edge.KanidmGuard("172.31.250.10:9000")
	kb, err := edge.Render(kanidm)
	if err != nil {
		t.Fatal(err)
	}
	if site := string(siteOf(t, kb, "books.example.test")); strings.Contains(site, "Auth-Time") {
		t.Errorf("behind a guard that names no sign-in time, the app is told one:\n%s", site)
	}
	// Only a guarded app is told: an app that signs people in itself has no guard to say it.
	native := withSignIn()
	native.Apps = []edge.App{{Name: "recipes.example.test", Dial: "172.31.240.34:9000", SignsIn: true, AuthTime: true}}
	if _, err := edge.Render(native); err == nil {
		t.Error("rendered an app that signs people in itself, told when they signed in")
	}
}

// UnixSeconds is the one sign-in time the edge passes on (#253, #309): one value of digits, no sign, no leading zero, at
// most twelve. The request matrix checks it in Caddy; this checks the pattern itself, value by value.
func TestUnixSecondsTakesOneValueOfDigitsOnly(t *testing.T) {
	testenv.Isolate(t)
	re := regexp.MustCompile(edge.UnixSeconds)
	for v, want := range map[string]bool{
		"1763990000":             true,
		"1":                      true,
		"999999999999":           true,  // twelve digits
		"1763990000,1763990001":  false, // twice, as Caddy joins a header sent twice
		"1763990000, 1763990001": false,
		"17,63":                  false, // twice, short
		"-1763990000":            false, // a sign
		"+1763990000":            false,
		"17639900x0":             false, // a letter
		"1763990000s":            false,
		"01763990000":            false, // a leading zero
		"0":                      false,
		"1000000000000":          false, // thirteen digits
		"":                       false,
		" 1763990000":            false,
		"1763990000\n":           false,
		"1763990000\n1":          false,
		"１７６３９９００００":             false, // full-width digits
		"1.76399e9":              false,
	} {
		if got := re.MatchString(v); got != want {
			t.Errorf("%q: passed on %v, want %v", v, got, want)
		}
	}
}

// withTheMailAddress is the primary with two guarded apps: BentoPDF, which doesn't ask for the person's mail address,
// and Philobiblos at books.example.test, whose manifest asks for it (identity.email, homerslab-v2; #248).
func withTheMailAddress() edge.Config {
	c := withAGuardedApp()
	c.Apps = append(c.Apps, edge.App{Name: "books.example.test", Dial: "172.31.240.18:8080", Guard: edge.AuthentikGuard("172.31.250.10:9000"), Email: true})
	return c
}

// The verified mail address (#248): only an app that asks is told, and only from the guard's own answer, one plain
// address; the client's own X-HomersLab-Email is deleted first on every name, as every X-HomersLab-* header. A guard
// that names no verified address (oauth2-proxy's answer can't say one is) tells nobody. The request matrix checks it in
// Caddy itself.
func TestOnlyAnAppThatAsksIsToldThePersonsVerifiedMailAddress(t *testing.T) {
	testenv.Isolate(t)
	b, err := edge.Render(withTheMailAddress())
	if err != nil {
		t.Fatal(err)
	}
	if edge.AuthentikGuard("").Email == "" || edge.KanidmGuard("").Email != "" {
		t.Fatalf("Authentik's guard names the verified mail address in %q, Kanidm's in %q", edge.AuthentikGuard("").Email, edge.KanidmGuard("").Email)
	}
	from := "{http.reverse_proxy.header." + edge.AuthentikGuard("").Email + "}"
	books := string(siteOf(t, b, "books.example.test"))
	set := fmt.Sprintf(`{"handler":"headers","request":{"set":{%q:[%q]}}}`, edge.EmailHeader, from)
	only := fmt.Sprintf(`"match":[{"vars_regexp":{%q:{"pattern":%q}}}]`, from, edge.MailAddress)
	compact := func(s string) string {
		var buf bytes.Buffer
		_ = json.Compact(&buf, []byte(s))
		return buf.String()
	}
	if c := compact(books); strings.Count(c, edge.EmailHeader) != 1 || !strings.Contains(c, `{"handle":[`+set+"],"+only+"}") {
		t.Errorf("the app that asks: its site sets %s other than from the guard's one plain address:\n%s", edge.EmailHeader, books)
	}
	if pdf := string(siteOf(t, b, "pdf.example.test")); strings.Contains(pdf, edge.EmailHeader) || strings.Contains(pdf, edge.AuthentikGuard("").Email) {
		t.Errorf("the app that doesn't ask: its site names the mail address:\n%s", pdf)
	}
	if !strings.Contains(books, `"X-Homerslab-*"`) || !strings.Contains(string(siteOf(t, b, "pdf.example.test")), `"X-Homerslab-*"`) {
		t.Error("a site doesn't delete the client's X-HomersLab-* headers")
	}
	// Kanidm's guard names none: the app that asks is told nothing, never an address it can't vouch for.
	kanidm := withTheMailAddress()
	kanidm.Apps[1].Guard = edge.KanidmGuard("172.31.250.10:9000")
	kb, err := edge.Render(kanidm)
	if err != nil {
		t.Fatal(err)
	}
	if site := string(siteOf(t, kb, "books.example.test")); strings.Contains(site, edge.EmailHeader) {
		t.Errorf("behind a guard that names no verified mail address, the app is told one:\n%s", site)
	}
	// Only a guarded app is told: an app that signs people in itself has no guard to say it.
	native := withSignIn()
	native.Apps = []edge.App{{Name: "recipes.example.test", Dial: "172.31.240.34:9000", SignsIn: true, Email: true}}
	if _, err := edge.Render(native); err == nil {
		t.Error("rendered an app that signs people in itself, told their mail address")
	}
}

// MailAddress is the one mail address the edge passes on (#248): one plain address, as Philobiblos's mail-domain rule
// takes it (no display name, no comma, no line break, no space). The request matrix checks it in Caddy; this checks the
// pattern itself, value by value.
func TestMailAddressTakesOnePlainAddressOnly(t *testing.T) {
	testenv.Isolate(t)
	re := regexp.MustCompile(edge.MailAddress)
	for v, want := range map[string]bool{
		"ines@ferreira.family":                      true,
		"Ines.Ferreira+books@Example.Test":          true,
		"a@b.co":                                    true,
		"o'brien@example.test":                      true,
		"x@mail.sub.example.test":                   true,
		"ines@ferreira.family, eve@evil.test":       false, // twice, as Caddy joins a header sent twice
		"ines@ferreira.family,eve@evil.test":        false,
		"Inês <ines@ferreira.family>":               false, // a display name
		"<ines@ferreira.family>":                    false,
		"ines@ferreira.family\n":                    false, // a line break
		"ines@ferreira.family\r\nX-A: b":            false,
		" ines@ferreira.family":                     false, // a space
		"ines ferreira@example.test":                false,
		"\"ines\"@example.test":                     false, // a quoted local part
		"ines@localhost":                            false, // no dot in its domain
		"ines@":                                     false,
		"@example.test":                             false,
		"ines":                                      false,
		"":                                          false,
		"ines@@example.test":                        false,
		"ines@example.test@evil.test":               false,
		"ines@-example.test":                        false, // a label starting with a dash
		"ines@example-.test":                        false,
		"ines@example..test":                        false,
		"ines@example.test.":                        false,
		"ines@[192.0.2.1]":                          false, // an address literal
		"inês@example.test":                         false, // not ASCII: not passed on, never mangled
		"ines@exämple.test":                         false,
		"{http.request.host}@example.test":          false, // a placeholder's braces
		"ines;x@example.test":                       false,
		".ines@example.test":                        false, // a dot at either end of the local part, or twice
		"ines.@example.test":                        false,
		"in..es@example.test":                       false,
		"ines@127.0.0.1":                            false, // an address in numbers
		"ines@example.123":                          false,
		"ines@a.b.c.d.e.f.g.h.example.test":         false, // ten labels
		"ines@a.b.c.d.e.f.g.example.test":           true,
		"ines@" + strings.Repeat("a", 64) + ".test": false, // a label over 63
		"ines@" + strings.Repeat("a", 63) + ".test": true,
	} {
		if got := re.MatchString(v); got != want {
			t.Errorf("%q: passed on %v, want %v", v, got, want)
		}
	}
}
