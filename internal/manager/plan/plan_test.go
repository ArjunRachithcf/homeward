package plan_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ArjunRachithcf/homeward/internal/catalog"
	"github.com/ArjunRachithcf/homeward/internal/engine"
	"github.com/ArjunRachithcf/homeward/internal/manager/plan"
	"github.com/ArjunRachithcf/homeward/internal/node"
	"github.com/ArjunRachithcf/homeward/internal/testenv"
)

const gib = 1 << 30

var (
	digestA  = "sha256:" + strings.Repeat("a", 64)
	digestB  = "sha256:" + strings.Repeat("b", 64)
	made     = time.Date(2026, 11, 11, 9, 30, 0, 0, time.UTC)
	official = plan.From{ID: "official", Publisher: "Homeward"}
)

// definition is a small app in two services, with what the planner reads of it.
func definition() catalog.App {
	no := false
	return catalog.App{
		ID: "pictures", Name: "Pictures", Purpose: "Photos", Category: "photos", Tier: catalog.Verified, Digest: "sha256:" + strings.Repeat("d", 64),
		Versions: catalog.Versions{App: "v2.0.1", Images: []catalog.Image{
			{Service: "web", Digests: map[catalog.Engine]map[catalog.Arch]string{
				catalog.Docker: {catalog.X86_64: digestA, catalog.ARM64: digestB},
				catalog.Podman: {catalog.X86_64: digestA},
			}},
			{Service: "db", Digests: map[catalog.Engine]map[catalog.Arch]string{
				catalog.Docker: {catalog.X86_64: digestB, catalog.ARM64: digestA},
				catalog.Podman: {catalog.X86_64: digestB, catalog.ARM64: digestA},
			}},
		}},
		SignIn:   []catalog.SignIn{{Method: catalog.OIDC}, {Method: catalog.Guard}},
		Names:    catalog.Names{Name: "pictures", Service: "web", Port: 8080, Exposure: "mesh", Public: true},
		Audience: catalog.Audience{Default: "adults"},
		Data: []catalog.Data{
			{What: "The library", Service: "web", Path: "/data"},
			{What: "Its database", Service: "db", Dump: &catalog.Dump{Command: []string{"pg_dump"}, File: "db.sql"}},
			{What: "Thumbnails", Service: "web", Path: "/cache", Backup: &no, Why: "Made again from the library"},
		},
		Secrets:   []catalog.Secret{{Name: "db-password", What: "the database password", UID: 999}},
		Health:    []catalog.Health{{Service: "web", Compose: true}},
		Resources: catalog.Resources{MemoryMiB: 2048, DiskGiB: 10, Grows: "the library", GPU: catalog.GPU{Need: "none"}},
	}
}

func project() engine.Project {
	return engine.Project{Name: "homerslab-pictures", Services: []engine.Service{
		{Name: "db", Image: "postgres:16@" + digestB},
		{Name: "web", Image: "example/pictures:v2.0.1@" + digestA},
	}}
}

func authentik() plan.Provider {
	return plan.Provider{ID: "authentik", Name: "Authentik", Provides: []catalog.SignInMethod{catalog.OIDC, catalog.LDAP, catalog.Guard}, AuthTime: true, Email: true}
}

// household is the Ferreiras' household: an admin, an adult and a kid, on a primary with 32 GB of memory and an
// NVIDIA GPU, and 400 GB free.
func household() plan.Household {
	return plan.Household{
		Name: "The Ferreira household", Domain: "ferreira.family", Meshes: []string{"NetBird"}, Provider: authentik(),
		People: []plan.Person{{Name: "Inês Ferreira", Role: "admin"}, {Name: "Rui Ferreira", Role: "adult"}, {Name: "Tomás Ferreira", Role: "kid"}},
		Primary: plan.Node{Engine: catalog.Docker, Facts: node.Facts{
			Hostname: "study-pc", Architecture: "x86_64", MemoryBytes: 32 * gib, MemoryAvailableBytes: 20 * gib, TPM: node.TPM{Present: true, Version: "2.0"},
			GPUs:  []node.GPU{{Vendor: "NVIDIA", Model: "GeForce RTX 3060", PCIID: "10de:2504"}},
			Space: &node.Space{Path: "/var/lib/homeward", FreeBytes: 400e9, SizeBytes: 1e12},
		}},
	}
}

func make_(t *testing.T, d catalog.App, h plan.Household) plan.Plan {
	t.Helper()
	p, err := plan.Make(d, official, project(), h, made)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A plan holds what installing creates, where it runs, what is backed up and when, its extras and the resources check
// (spec: The install plan).
func TestAPlanSaysWhatInstallingDoes(t *testing.T) {
	testenv.Isolate(t)
	d := definition()
	d.Extras = []catalog.Extra{{ID: "render", Kind: "device", Service: "web", Device: "/dev/dri/renderD128", Why: "Smaller videos", Optional: true}}
	p := make_(t, d, household())

	if p.Kind != "install" || !strings.HasPrefix(p.ID, "p-") || !p.MadeAt.Equal(made) {
		t.Errorf("plan %s, kind %s, made %s", p.ID, p.Kind, p.MadeAt)
	}
	check := func(what string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", what, got, want)
		}
	}
	check("app", p.App, plan.App{ID: "pictures", Name: "Pictures", Purpose: "Photos", Version: "v2.0.1", Tier: catalog.Verified, Catalog: "official", Publisher: "Homeward", Definition: "sha256:" + strings.Repeat("d", 64)})
	check("name", p.Name, plan.Name{Host: "pictures.ferreira.family", Meshes: []string{"NetBird"}, Exposure: "mesh", PublicAllowed: true})
	check("audience", p.Audience, plan.Audience{Default: "adults", People: []plan.Person{{Name: "Inês Ferreira", Role: "admin"}, {Name: "Rui Ferreira", Role: "adult"}}})
	check("sign-in", p.SignIn, plan.SignIn{Method: catalog.OIDC, Provider: authentik(), Creates: "oidc-client"}) // no env: not wired
	check("backups", p.Backups, plan.Backups{Every: "hour", RestoreTest: "week",
		Data: []plan.BackedUp{{What: "The library", Kind: "folder", Data: "web:/data"}, {What: "Its database", Kind: "dump", Data: "db:db.sql"}},
		Left: []plan.NotBackedUp{{What: "Thumbnails", Why: "Made again from the library"}}})
	check("placement", p.Placement, plan.Placement{Node: "study-pc", Architecture: "x86_64", Engine: catalog.Docker, Project: "homerslab-pictures",
		Services: []plan.Service{{Name: "db", Image: "postgres:16@" + digestB, Digest: digestB}, {Name: "web", Image: "example/pictures:v2.0.1@" + digestA, Digest: digestA}}})
	check("extras", p.Extras, []plan.Extra{{ID: "render", Kind: "device", Service: "web", Device: "/dev/dri/renderD128", Why: "Smaller videos", Optional: true}})
	check("secrets", p.Secrets, []plan.Secret{{Name: "db-password", What: "the database password", SealedTo: "tpm"}})
	check("resources", p.Resources, plan.Resources{
		Memory: plan.Amount{NeedsBytes: 2 * gib, FreeBytes: 20 * gib}, Disk: plan.Amount{NeedsBytes: 10 * gib, FreeBytes: 400e9, Grows: "the library"},
		GPU: plan.GPU{Need: "none", Usable: []string{}}, Warnings: []plan.Warning{}})
	if !p.Risky {
		t.Error("a plan with an extra needs the passkey")
	}

	h := household()
	h.Primary.Facts.TPM = node.TPM{}
	if s := make_(t, definition(), h).Secrets[0].SealedTo; s != "host" {
		t.Errorf("without a TPM, secrets are sealed to %q, want host", s)
	}
	if make_(t, definition(), household()).Risky {
		t.Error("a plan with no extra needs no passkey")
	}
}

// The plan uses the first sign-in method, in the app's order of preference, that the identity provider provides
// (spec: Adapter contracts, the sign-in method).
func TestThePlanUsesTheFirstSignInMethodTheProviderProvides(t *testing.T) {
	testenv.Isolate(t)
	all := []catalog.SignInMethod{catalog.OIDC, catalog.LDAP, catalog.Guard}
	for _, c := range []struct {
		app      []catalog.SignInMethod
		provides []catalog.SignInMethod
		want     catalog.SignInMethod
		creates  string
	}{
		{all, all, catalog.OIDC, "oidc-client"},
		{all, []catalog.SignInMethod{catalog.Guard, catalog.LDAP}, catalog.LDAP, "ldap-access"},
		{all, []catalog.SignInMethod{catalog.Guard}, catalog.Guard, "guard"},
		{[]catalog.SignInMethod{catalog.LDAP, catalog.OIDC}, all, catalog.LDAP, "ldap-access"},
		{[]catalog.SignInMethod{catalog.Guard}, all, catalog.Guard, "guard"},
	} {
		d, h := definition(), household()
		d.SignIn = nil
		for _, m := range c.app {
			d.SignIn = append(d.SignIn, catalog.SignIn{Method: m})
		}
		h.Provider.Provides = c.provides
		got := make_(t, d, h).SignIn
		if got.Method != c.want || got.Creates != c.creates {
			t.Errorf("the app lists %v, the provider provides %v: %s (%s), want %s (%s)", c.app, c.provides, got.Method, got.Creates, c.want, c.creates)
		}
		// A guarded app gets the edge's identity contract, and the plan says so (#236); no other does.
		if identity := map[bool]string{true: catalog.EdgeIdentity}[c.want == catalog.Guard]; got.Identity != identity {
			t.Errorf("the app signs in by %s: identity %q, want %q", got.Method, got.Identity, identity)
		}
	}

	// An app that relies on the edge's identity contract, planned with another method, isn't wired: it would get none.
	d, h := definition(), household()
	d.SignIn = []catalog.SignIn{{Method: catalog.LDAP}, {Method: catalog.Guard}}
	d.Identity = &catalog.Identity{Edge: catalog.EdgeIdentity}
	if got := make_(t, d, h).SignIn; got.Method != catalog.LDAP || got.Wired || got.Identity != "" {
		t.Errorf("an app relying on the identity contract, by LDAP: %+v, want it not wired", got)
	}
	d.SignIn = []catalog.SignIn{{Method: catalog.Guard}}
	if got := make_(t, d, h).SignIn; !got.Wired || got.Identity != catalog.EdgeIdentity {
		t.Errorf("an app relying on the identity contract, guarded: %+v", got)
	}
	// The sign-in time (#253): the plan names homerslab-v2, and says the app is told when the person signed in, only for
	// an app whose manifest asks; homerslab-v2 alone tells it nothing more.
	for _, c := range []struct {
		id       catalog.Identity
		authTime bool
	}{{catalog.Identity{Edge: catalog.EdgeIdentityAuthTime, AuthTime: true}, true}, {catalog.Identity{Edge: catalog.EdgeIdentityAuthTime}, false}} {
		d.Identity = &c.id
		if got := make_(t, d, h).SignIn; !got.Wired || got.Identity != catalog.EdgeIdentityAuthTime || got.AuthTime != c.authTime {
			t.Errorf("an app on %+v, guarded: %+v, want homerslab-v2, told the sign-in time %v", c.id, got, c.authTime)
		}
	}
	// A provider whose guard names no sign-in time (Kanidm's oauth2-proxy): the plan isn't wired, rather than promise it.
	d.Identity = &catalog.Identity{Edge: catalog.EdgeIdentityAuthTime, AuthTime: true}
	kanidm := household()
	kanidm.Provider = plan.Provider{ID: "kanidm", Name: "Kanidm", Provides: kanidm.Provider.Provides}
	if got := make_(t, d, kanidm).SignIn; got.Wired || got.AuthTime {
		t.Errorf("an app asking the sign-in time, behind a guard that names none: %+v, want it not wired, told nothing", got)
	}
	d.SignIn, d.Identity = []catalog.SignIn{{Method: catalog.LDAP}, {Method: catalog.Guard}}, &catalog.Identity{Edge: catalog.EdgeIdentityAuthTime, AuthTime: true}
	if got := make_(t, d, h).SignIn; got.Wired || got.AuthTime || got.Identity != "" {
		t.Errorf("an app asking the sign-in time, by LDAP: %+v, want it not wired, told nothing", got)
	}
	// The verified mail address (#248): the plan says the app is told it only when its manifest asks. Absent is a state
	// the app keeps anyway (an address nobody verified), so behind a guard that can't vouch for one (Kanidm's
	// oauth2-proxy) the plan is wired, and says it isn't told; by LDAP it isn't wired, as any identity contract.
	d.SignIn = []catalog.SignIn{{Method: catalog.Guard}}
	for _, c := range []struct {
		id    catalog.Identity
		email bool
	}{{catalog.Identity{Edge: catalog.EdgeIdentityAuthTime, Email: true}, true}, {catalog.Identity{Edge: catalog.EdgeIdentityAuthTime, AuthTime: true}, false},
		{catalog.Identity{Edge: catalog.EdgeIdentityAuthTime, AuthTime: true, Email: true}, true}} {
		d.Identity = &c.id
		if got := make_(t, d, h).SignIn; !got.Wired || got.Identity != catalog.EdgeIdentityAuthTime || got.Email != c.email || got.AuthTime != c.id.AuthTime {
			t.Errorf("an app on %+v, guarded: %+v, want homerslab-v2, told the mail address %v", c.id, got, c.email)
		}
	}
	d.Identity = &catalog.Identity{Edge: catalog.EdgeIdentityAuthTime, Email: true}
	if got := make_(t, d, kanidm).SignIn; !got.Wired || got.Email {
		t.Errorf("an app asking the mail address, behind a guard that can't vouch for one: %+v, want it wired, told none", got)
	}
	d.SignIn = []catalog.SignIn{{Method: catalog.LDAP}, {Method: catalog.Guard}}
	if got := make_(t, d, h).SignIn; got.Wired || got.Email || got.Identity != "" {
		t.Errorf("an app asking the mail address, by LDAP: %+v, want it not wired, told nothing", got)
	}

	d, h = definition(), household()
	d.SignIn = []catalog.SignIn{{Method: catalog.OIDC}}
	h.Provider.Provides = []catalog.SignInMethod{catalog.Guard}
	if _, err := plan.Make(d, official, project(), h, made); !errors.Is(err, plan.ErrNoSignInMethod) {
		t.Errorf("no method in common: %v, want ErrNoSignInMethod", err)
	}
}

// The plan names the OIDC client installing creates: its redirect addresses are exactly the app's callbacks on its one
// canonical URL, the household's port included (ADR 0021, #92), or its own apps' addresses, and follow the name the
// app actually gets (#20, adversarial review round 2). It says whether Homeward can set the method up today (wired).
func TestAnOIDCPlanNamesItsClientsRedirectAddressesOnTheAppsOwnURLAndWhetherItIsWired(t *testing.T) {
	testenv.Isolate(t)
	d, h := definition(), household()
	uid := 911
	takes := &catalog.OIDCEnv{ClientID: "ID", ClientSecretFile: "SECRET_FILE", Issuer: "ISSUER"}
	d.SignIn = []catalog.SignIn{{Method: catalog.OIDC, RedirectURIs: []string{"/auth/callback", "/settings", "app.pictures:///callback"}, Env: takes, SecretUID: &uid},
		{Method: catalog.Guard}}
	h.Port = 9443
	got := make_(t, d, h)
	want := []string{"https://pictures.ferreira.family:9443/auth/callback", "https://pictures.ferreira.family:9443/settings", "app.pictures:///callback"}
	if got.SignIn.Method != catalog.OIDC || !got.SignIn.Wired || !reflect.DeepEqual(got.SignIn.RedirectURIs, want) {
		t.Errorf("on port 9443: %+v, want OIDC, wired, redirect addresses %v", got.SignIn, want)
	}
	h.Port = 443
	if p := make_(t, d, h); p.SignIn.RedirectURIs[0] != "https://pictures.ferreira.family/auth/callback" || p.ID == got.ID {
		t.Errorf("on 443: %v (plan %s, on 9443 %s): the port is part of the URL, and of the plan", p.SignIn.RedirectURIs, p.ID, got.ID)
	}
	h.Installed = []plan.Installed{{App: "other", Name: "pictures"}}
	if p := make_(t, d, h); p.SignIn.RedirectURIs[0] != "https://pictures-2.ferreira.family/auth/callback" {
		t.Errorf("when the name is taken: %v", p.SignIn.RedirectURIs)
	}

	d.SignIn[0].Env = nil // the manifest doesn't say how the app takes its client: still the app's first choice
	if p := make_(t, d, h); p.SignIn.Method != catalog.OIDC || p.SignIn.Wired {
		t.Errorf("OIDC that Homeward can't set up yet: %+v, want it shown, not wired", p.SignIn)
	}
	d.SignIn = []catalog.SignIn{{Method: catalog.LDAP}}
	if p := make_(t, d, h); p.SignIn.Method != catalog.LDAP || p.SignIn.Wired || p.SignIn.Creates != "ldap-access" {
		t.Errorf("an LDAP plan whose manifest doesn't say how the app takes its directory: %+v, want not wired", p.SignIn)
	}
	// Once the manifest says how the app takes its directory, Homeward sets it up (#204).
	d.SignIn[0].LDAP = &catalog.LDAPEnv{URL: "LDAP_URL", BaseDN: "LDAP_BASE_DN", UserDN: "LDAP_USER_DN"}
	if p := make_(t, d, h); p.SignIn.Method != catalog.LDAP || !p.SignIn.Wired || len(p.SignIn.RedirectURIs) > 0 || p.SignIn.Identity != "" {
		t.Errorf("an LDAP plan: %+v, want wired, no redirect addresses, no identity contract", p.SignIn)
	}
	d.SignIn = []catalog.SignIn{{Method: catalog.Guard}}
	if p := make_(t, d, h); p.SignIn.RedirectURIs != nil || !p.SignIn.Wired {
		t.Errorf("a guarded plan: %+v, want no redirect addresses, wired", p.SignIn)
	}
}

// The resources check warns when the primary lacks the memory, disk or GPU the app asks for, or a build of it for
// its architecture and engine (story 18).
func TestTheResourcesCheckWarnsWhenThePrimaryLacks(t *testing.T) {
	testenv.Isolate(t)
	for name, c := range map[string]struct {
		edit   func(*catalog.App, *plan.Household)
		want   []plan.Warning
		usable []string
	}{
		"enough of everything": {func(*catalog.App, *plan.Household) {}, []plan.Warning{}, []string{}},
		"not enough memory": {func(d *catalog.App, h *plan.Household) { h.Primary.Facts.MemoryBytes = 1 * gib },
			[]plan.Warning{{Kind: "memory", NeedsBytes: 2 * gib, FreeBytes: 1 * gib}}, []string{}},
		"memory in use": {func(d *catalog.App, h *plan.Household) { h.Primary.Facts.MemoryAvailableBytes = 1 * gib },
			[]plan.Warning{{Kind: "memory", NeedsBytes: 2 * gib, FreeBytes: 1 * gib}}, []string{}},
		"memory the household's apps already take": {func(d *catalog.App, h *plan.Household) {
			h.Installed = []plan.Installed{{App: "films", MemoryMiB: 31 * 1024}}
		}, []plan.Warning{{Kind: "memory", NeedsBytes: 2 * gib, FreeBytes: 1 * gib}}, []string{}},
		"not enough disk": {func(d *catalog.App, h *plan.Household) { h.Primary.Facts.Space.FreeBytes = 5 * gib },
			[]plan.Warning{{Kind: "disk", NeedsBytes: 10 * gib, FreeBytes: 5 * gib}}, []string{}},
		"a disk that can't say": {func(d *catalog.App, h *plan.Household) { h.Primary.Facts.Space = nil },
			[]plan.Warning{{Kind: "disk", NeedsBytes: 10 * gib, Unknown: true}}, []string{}},
		"a GPU it requires, and none": {func(d *catalog.App, h *plan.Household) {
			d.Resources.GPU = catalog.GPU{Need: "required", Vendors: []string{"nvidia"}, For: "transcoding"}
			h.Primary.Facts.GPUs = []node.GPU{}
		}, []plan.Warning{{Kind: "gpu"}}, []string{}},
		"a GPU it requires, of another maker": {func(d *catalog.App, h *plan.Household) {
			d.Resources.GPU = catalog.GPU{Need: "required", Vendors: []string{"intel", "amd"}, For: "transcoding"}
		}, []plan.Warning{{Kind: "gpu"}}, []string{}},
		"a GPU it requires, and there": {func(d *catalog.App, h *plan.Household) {
			d.Resources.GPU = catalog.GPU{Need: "required", Vendors: []string{"nvidia"}, For: "transcoding"}
		}, []plan.Warning{}, []string{"NVIDIA GeForce RTX 3060"}},
		"a GPU it can do without": {func(d *catalog.App, h *plan.Household) {
			d.Resources.GPU = catalog.GPU{Need: "optional", Vendors: []string{"intel"}, For: "faces"}
		}, []plan.Warning{}, []string{}},
		"no build for the architecture": {func(d *catalog.App, h *plan.Household) {
			h.Primary.Engine = catalog.Podman
			h.Primary.Facts.Architecture = "arm64"
		},
			[]plan.Warning{{Kind: "build", Services: []string{"web"}}}, []string{}},
		"everything short at once": {func(d *catalog.App, h *plan.Household) {
			d.Resources.GPU = catalog.GPU{Need: "required", Vendors: []string{"amd"}, For: "transcoding"}
			h.Primary.Facts.MemoryBytes, h.Primary.Facts.Space.FreeBytes = gib, gib
		}, []plan.Warning{{Kind: "memory", NeedsBytes: 2 * gib, FreeBytes: gib}, {Kind: "disk", NeedsBytes: 10 * gib, FreeBytes: gib}, {Kind: "gpu"}}, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			d, h := definition(), household()
			c.edit(&d, &h)
			r := make_(t, d, h).Resources
			if !reflect.DeepEqual(r.Warnings, c.want) || !reflect.DeepEqual(r.GPU.Usable, c.usable) {
				t.Errorf("warnings %+v, usable %v\nwant %+v, usable %v", r.Warnings, r.GPU.Usable, c.want, c.usable)
			}
		})
	}
}

// A plan is known by its id, a hash of what it says: the same household and definition give the same plan, and any
// change gives a new one. When it was made isn't part of it.
func TestAPlanIsKnownByWhatItSays(t *testing.T) {
	testenv.Isolate(t)
	first := make_(t, definition(), household())
	again, err := plan.Make(definition(), official, project(), household(), made.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID {
		t.Errorf("the same plan an hour later is %s, want %s", again.ID, first.ID)
	}
	// What the node has free is measured when the plan is made; it moves all the time, so it isn't what makes a plan
	// new. Whether the app fits is: a warning changes the plan.
	h := household()
	h.Primary.Facts.Space.FreeBytes -= 3e6
	if p := make_(t, definition(), h); p.ID != first.ID {
		t.Errorf("a few megabytes less free disk made a new plan, %s", p.ID)
	}
	for name, edit := range map[string]func(*catalog.App, *plan.Household){
		"a new person": func(_ *catalog.App, h *plan.Household) {
			h.People = append(h.People, plan.Person{Name: "Ana", Role: "adult"})
		},
		"another domain": func(_ *catalog.App, h *plan.Household) { h.Domain = "ferreira.casa" },
		"another provider": func(_ *catalog.App, h *plan.Household) {
			h.Provider = plan.Provider{ID: "kanidm", Name: "Kanidm", Provides: h.Provider.Provides}
		},
		"less memory":    func(_ *catalog.App, h *plan.Household) { h.Primary.Facts.MemoryBytes = gib },
		"another engine": func(_ *catalog.App, h *plan.Household) { h.Primary.Engine = catalog.Podman },
		"an app that leaves too little memory": func(_ *catalog.App, h *plan.Household) {
			h.Installed = []plan.Installed{{App: "films", MemoryMiB: 31 * 1024}}
		},
		"a newer version":      func(d *catalog.App, _ *plan.Household) { d.Versions.App = "v2.0.2" },
		"another definition":   func(d *catalog.App, _ *plan.Household) { d.Digest = "sha256:" + strings.Repeat("e", 64) },
		"another default view": func(d *catalog.App, _ *plan.Household) { d.Audience.Default = "everyone" },
	} {
		d, h := definition(), household()
		edit(&d, &h)
		if p := make_(t, d, h); p.ID == first.ID {
			t.Errorf("%s: still plan %s", name, p.ID)
		}
	}
}

// The compose file and the manifest describe the same services: an image the manifest doesn't pin, or a pin for a
// service the compose file doesn't run, makes no plan.
func TestADefinitionWhoseComposeFileDisagreesMakesNoPlan(t *testing.T) {
	testenv.Isolate(t)
	extra := project()
	extra.Services = append(extra.Services, engine.Service{Name: "worker", Image: "example/worker@" + digestA})
	missing := project()
	missing.Services = missing.Services[1:]
	unpinned := project()
	unpinned.Services[0].Image = "postgres:16"
	short := project()
	short.Services[0].Image = "postgres:16@sha256:abc"
	trailing := project()
	trailing.Services[0].Image = "postgres:16@sha256:" + strings.Repeat("b", 64) + "-or-latest"
	for name, p := range map[string]engine.Project{"a service the manifest doesn't pin": extra, "a pin with no service": missing,
		"an image by tag": unpinned, "a digest too short": short, "a digest and more": trailing} {
		if _, err := plan.Make(definition(), official, p, household(), made); !errors.Is(err, plan.ErrDefinition) {
			t.Errorf("%s: %v, want ErrDefinition", name, err)
		}
	}
	for name, edit := range map[string]func(*catalog.App){
		"its name on a service it doesn't run": func(d *catalog.App) { d.Names.Service = "serverr" },
		"data in a service it doesn't run":     func(d *catalog.App) { d.Data[1].Service = "database" },
		"a health check on no service":         func(d *catalog.App) { d.Health[0].Service = "worker" },
		"an extra for no service": func(d *catalog.App) {
			d.Extras = []catalog.Extra{{ID: "lan", Kind: "network", Service: "worker", Why: "x"}}
		},
	} {
		d := definition()
		edit(&d)
		if _, err := plan.Make(d, official, project(), household(), made); !errors.Is(err, plan.ErrDefinition) {
			t.Errorf("%s: %v, want ErrDefinition", name, err)
		}
	}
}

// An app's name never takes one that the platform, the mesh, the web or mail already uses, a node's name, or another
// app's: the plan says why, and takes the next free one (#18, adversarial review round 2).
func TestAPlanNeverTakesAReservedName(t *testing.T) {
	testenv.Isolate(t)
	for _, c := range []struct {
		name, why, host string
	}{
		{"auth", "platform", "auth-2"}, {"admin", "platform", "admin-2"}, {"home", "platform", "home-2"},
		{"validation", "mesh", "validation-2"}, {"_acme-challenge", "dns", "acme-challenge"}, {"_dmarc", "dns", "dmarc"},
		{"www", "web", "www-2"}, {"mail", "mail", "mail-2"}, {"autodiscover", "mail", "autodiscover-2"},
		{"mta-sts", "mail", "mta-sts-2"}, {"study-pc", "node", "study-pc-2"}, {"films", "app", "films-2"},
	} {
		d, h := definition(), household()
		d.Names.Name = c.name
		h.Installed = []plan.Installed{{App: "jellyfin", Name: "films"}}
		got := make_(t, d, h).Name
		if got.Host != c.host+".ferreira.family" || got.Asked != c.name || got.Why != c.why {
			t.Errorf("%s: %s (asked %q, why %q), want %s because %s", c.name, got.Host, got.Asked, got.Why, c.host, c.why)
		}
	}
	d, h := definition(), household()
	d.Names.Name = "photos"
	h.Installed = []plan.Installed{{App: "immich", Name: "photos"}, {App: "photoprism", Name: "photos-2"}}
	if got := make_(t, d, h).Name; got.Host != "photos-3.ferreira.family" || got.Why != "app" {
		t.Errorf("a third photo app: %+v, want photos-3", got)
	}
	if got := make_(t, definition(), household()).Name; got.Asked != "" || got.Why != "" {
		t.Errorf("a free name: %+v, want no reason", got)
	}
}

// withLibrary is a household with storage locations (#28): the primary's own folder of films, backed up, and a NAS's
// share of music on the mesh, not backed up; and a folder on another node.
func withLibrary() plan.Household {
	h := household()
	h.Storage = []plan.Location{
		{ID: "films", Name: "Films", Kind: "folder", Node: "study-pc", Backup: true},
		{ID: "music", Name: "The NAS's music", Kind: "share"},
		{ID: "elsewhere", Name: "On the GPU box", Kind: "folder", Node: "gpu-box"},
	}
	return h
}

// A manifest asks for a storage location, and the plan says which one, and whether the app only reads it: read-only
// is the default, as for media (#28). Whether the location is backed up shows in the plan's backups.
func TestAPlanSaysWhichStorageLocationAnAppUsesAndHow(t *testing.T) {
	testenv.Isolate(t)
	d := definition()
	d.Storage = []catalog.Storage{
		{ID: "library", What: "The films it shows", Service: "web", Path: "/media"},
		{ID: "uploads", What: "What people upload", Service: "web", Path: "/uploads", Access: "read-write"},
	}
	p, err := plan.MakeWith(d, official, project(), withLibrary(), made, map[string]string{"library": "films", "uploads": "music"})
	if err != nil {
		t.Fatal(err)
	}
	want := []plan.Storage{
		{Ask: "library", What: "The films it shows", Service: "web", Path: "/media", Location: "films", Name: "Films", Kind: "folder", ReadOnly: true},
		{Ask: "uploads", What: "What people upload", Service: "web", Path: "/uploads", Location: "music", Name: "The NAS's music", Kind: "share", ReadOnly: false},
	}
	if !reflect.DeepEqual(p.Storage, want) {
		t.Errorf("the storage:\n got %+v\nwant %+v", p.Storage, want)
	}
	backups := []plan.LocationBackup{{Location: "films", Name: "Films", BackedUp: true}, {Location: "music", Name: "The NAS's music", BackedUp: false}}
	if !reflect.DeepEqual(p.Backups.Locations, backups) {
		t.Errorf("the backups of its locations: %+v", p.Backups.Locations)
	}
	// The location chosen, and whether it is backed up, are what the plan says: another is another plan.
	other, err := plan.MakeWith(d, official, project(), withLibrary(), made, map[string]string{"library": "music", "uploads": "music"})
	if err != nil || other.ID == p.ID {
		t.Errorf("another location, the same plan: %v", err)
	}
	h := withLibrary()
	h.Storage[0].Backup = false
	if again, _ := plan.MakeWith(d, official, project(), h, made, map[string]string{"library": "films", "uploads": "music"}); again.ID == p.ID {
		t.Error("a location's backup turned off, and the plan is the same")
	}
	// A location the app may write to is a risky change: the admin's passkey decides (#28). Read-only is not.
	if !p.Risky {
		t.Error("a plan that writes to a storage location needs no passkey")
	}
	d.Storage = d.Storage[:1]
	if ro, _ := plan.MakeWith(d, official, project(), withLibrary(), made, map[string]string{"library": "films"}); ro.Risky {
		t.Error("a plan that only reads a storage location needs the passkey")
	}
	// An app that asks for none says nothing of storage, as before.
	if p := make_(t, definition(), withLibrary()); p.Storage != nil || p.Backups.Locations != nil {
		t.Errorf("no storage asked: %+v %+v", p.Storage, p.Backups.Locations)
	}
}

// With one location the household has where the app runs, the plan takes it; with none, several, one that isn't there
// or one on another node, the plan can't be made until the admin chooses one that is.
func TestAPlanTakesAStorageLocationOnlyWhereItsClear(t *testing.T) {
	testenv.Isolate(t)
	d := definition()
	d.Storage = []catalog.Storage{{ID: "library", What: "The films it shows", Service: "web", Path: "/media"}}
	one := household()
	one.Storage = []plan.Location{{ID: "films", Name: "Films", Kind: "folder", Node: "study-pc"}, {ID: "away", Name: "Away", Kind: "folder", Node: "gpu-box"}}
	if p, err := plan.MakeWith(d, official, project(), one, made, nil); err != nil || p.Storage[0].Location != "films" {
		t.Errorf("the one location here: %+v %v", p.Storage, err)
	}
	for name, c := range map[string]struct {
		h      plan.Household
		chosen map[string]string
		want   error
	}{
		"no location":                 {household(), nil, plan.ErrStorageNeeded},
		"several, none chosen":        {withLibrary(), nil, plan.ErrStorageNeeded},
		"one that isn't there":        {withLibrary(), map[string]string{"library": "photos"}, plan.ErrNoSuchLocation},
		"a folder on another node":    {withLibrary(), map[string]string{"library": "elsewhere"}, plan.ErrNoSuchLocation},
		"a choice the app didn't ask": {withLibrary(), map[string]string{"library": "films", "other": "films"}, plan.ErrNoSuchLocation},
	} {
		if _, err := plan.MakeWith(d, official, project(), c.h, made, c.chosen); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	// One location, and an app that writes to it: never without the admin's choice.
	d.Storage[0].Access = "read-write"
	for name, c := range map[string]struct {
		h      plan.Household
		chosen map[string]string
		want   error
	}{
		"the one location, not chosen": {one, nil, plan.ErrStorageNeeded},
		"the one location, chosen":     {one, map[string]string{"library": "films"}, nil},
	} {
		if _, err := plan.MakeWith(d, official, project(), c.h, made, c.chosen); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	d.Storage[0].Service = "worker"
	if _, err := plan.MakeWith(d, official, project(), withLibrary(), made, map[string]string{"library": "films"}); !errors.Is(err, plan.ErrDefinition) {
		t.Errorf("storage for a service the compose file doesn't run: %v", err)
	}
}
