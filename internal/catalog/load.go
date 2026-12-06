package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ArjunRachithcf/homeward/internal/backup"
	"github.com/ArjunRachithcf/homeward/internal/storage"
	"github.com/ArjunRachithcf/homeward/internal/text"
)

var (
	idPattern     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Load reads a catalog folder: catalog.yaml, then every app under apps/, in id order.
func Load(fsys fs.FS) (*Catalog, error) {
	var c Catalog
	catalogFile, err := decode(fsys, "catalog.yaml", &c)
	if err != nil {
		return nil, err
	}
	if c.ID == "" || c.Name == "" || c.Publisher == "" {
		return nil, errors.New("catalog.yaml: id, name and publisher are required")
	}
	categories := map[string]bool{}
	for _, k := range c.Categories {
		if !idPattern.MatchString(k.ID) || k.Name == "" {
			return nil, fmt.Errorf("catalog.yaml: category %q needs an id and a name", k.ID)
		}
		categories[k.ID] = true
	}
	dirs, err := fs.ReadDir(fsys, "apps")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		a, err := loadApp(fsys, d.Name(), categories, catalogDigest(c.ID, catalogFile))
		if err != nil {
			return nil, fmt.Errorf("app %s: %w", d.Name(), err)
		}
		c.Apps = append(c.Apps, a)
	}
	slices.SortFunc(c.Apps, func(a, b App) int { return strings.Compare(a.ID, b.ID) })
	return &c, nil
}

// App is the catalog's app with that id.
func (c *Catalog) App(id string) (App, bool) {
	i := slices.IndexFunc(c.Apps, func(a App) bool { return a.ID == id })
	if i < 0 {
		return App{}, false
	}
	return c.Apps[i], true
}

// digest is a SHA-256 of parts, each prefixed by its length so that no two sets of parts read the same.
func digest(parts ...[]byte) string {
	h := sha256.New()
	for _, p := range parts {
		_ = binary.Write(h, binary.BigEndian, uint64(len(p)))
		h.Write(p)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// catalogDigest is what every app's digest starts from: its catalog's id and catalog.yaml.
func catalogDigest(id string, file []byte) func(manifest, compose []byte) string {
	return func(manifest, compose []byte) string { return digest([]byte(id), file, manifest, compose) }
}

// decode reads one YAML file strictly, a field the schema doesn't know being an error, and returns the bytes it read.
func decode(fsys fs.FS, name string, v any) ([]byte, error) {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: one document only", name)
	}
	return b, nil
}

func loadApp(fsys fs.FS, dir string, categories map[string]bool, digestOf func(manifest, compose []byte) string) (App, error) {
	var a App
	manifest, err := decode(fsys, path.Join("apps", dir, "app.yaml"), &a)
	if err != nil {
		return a, err
	}
	p := problems{}
	switch {
	case a.ID == "":
		p.add("id is required")
	case a.ID != dir:
		p.add("id %q isn't its folder's name, %q", a.ID, dir)
	case !idPattern.MatchString(a.ID):
		p.add("id %q: lowercase letters, digits and dashes", a.ID)
	}
	p.need(a.Name, "name")
	p.need(a.Purpose, "purpose")
	for field, v := range map[string]string{"name": a.Name, "purpose": a.Purpose} {
		if v != "" && !text.OneLine(v) {
			p.add("%s: one line of printable text (no control characters, line separators or bidirectional overrides)", field)
		}
	}
	p.need(a.Description, "description")
	if !categories[a.Category] {
		p.add("category %q isn't one of the catalog's", a.Category)
	}
	if a.Tier != Verified && a.Tier != Community {
		p.add("tier %q: verified or community", a.Tier)
	}
	file := func(field, name string) {
		clean := path.Clean(name)
		if name == "" || path.IsAbs(name) || clean == "." || strings.HasPrefix(clean, "..") {
			p.add("%s %q: a file in the app's folder", field, name)
			return
		}
		if fi, err := fs.Stat(fsys, path.Join("apps", dir, clean)); err != nil || fi.IsDir() {
			p.add("%s: no file %s", field, name)
		}
	}
	file("icon", a.Icon)
	for _, s := range a.Screenshots {
		file("screenshots", s.File)
		p.need(s.Caption, "screenshots' caption")
	}
	checkVersions(&p, a.Versions)
	checkSignIn(&p, a.SignIn)
	checkIdentity(&p, a.Identity, a.SignIn)
	checkNames(&p, a.Names)
	switch a.Audience.Default {
	case "everyone", "adults", "admins":
	default:
		p.add("audience.default %q: everyone, adults or admins", a.Audience.Default)
	}
	checkData(&p, a.Data)
	checkStorage(&p, a.Storage, a.Data)
	for _, s := range a.Secrets {
		if !idPattern.MatchString(s.Name) || s.What == "" || s.UID < 0 {
			p.add("secrets: %q needs a name, what it is, and the UID that reads it", s.Name)
		}
		if s.Name == ClientSecret {
			p.add("secrets: %q is reserved for the sign-in's client", s.Name)
		}
	}
	if len(a.Health) == 0 {
		p.add("health: at least one check")
	}
	for _, h := range a.Health {
		if h.Service == "" || (h.HTTP == nil) == !h.Compose || (h.HTTP != nil && (h.HTTP.Port <= 0 || !strings.HasPrefix(h.HTTP.Path, "/"))) {
			p.add("health: each check is a service's http port and path, or its compose healthcheck")
		}
	}
	checkResources(&p, a.Resources)
	checkExtras(&p, a.Extras)

	compose, err := fs.ReadFile(fsys, path.Join("apps", dir, "compose.yaml"))
	switch {
	case a.Host == nil && err != nil:
		p.add("compose.yaml: an app in containers needs its compose file")
	case a.Host != nil && err == nil:
		p.add("compose.yaml: a host app has none")
	case a.Host != nil:
		checkHost(&p, a.Host)
	default:
		a.Compose = compose
		checkVolumes(&p, a.Data, compose)
	}
	a.Digest = digestOf(manifest, a.Compose)
	return a, p.err()
}

func checkVersions(p *problems, v Versions) {
	p.need(v.App, "versions.app")
	seen := map[string]bool{}
	for _, im := range v.Images {
		if seen[im.Service] {
			p.add("versions.images: %s pinned twice", im.Service)
		}
		seen[im.Service] = true
		if im.Service == "" || len(im.Digests) == 0 {
			p.add("versions.images: each names its service and its digests")
		}
		for e, arches := range im.Digests {
			if e != Docker && e != Podman {
				p.add("versions.images %s: engine %q: docker or podman", im.Service, e)
			}
			for arch, d := range arches {
				if arch != X86_64 && arch != ARM64 {
					p.add("versions.images %s: architecture %q: x86_64 or arm64", im.Service, arch)
				}
				if !digestPattern.MatchString(d) {
					p.add("versions.images %s: %q isn't a sha256 digest", im.Service, d)
				}
			}
		}
	}
}

func checkSignIn(p *problems, methods []SignIn) {
	if len(methods) == 0 {
		p.add("signIn: at least one method")
	}
	seen := map[SignInMethod]bool{}
	for _, m := range methods {
		switch m.Method {
		case OIDC, LDAP, Guard:
		default:
			p.add("signIn: method %q: oidc, ldap or guard", m.Method)
		}
		if seen[m.Method] {
			p.add("signIn: %s twice", m.Method)
		}
		seen[m.Method] = true
		if m.Method != LDAP && m.LDAP != nil {
			p.add("signIn: %s takes no ldap", m.Method)
		}
		switch m.Method {
		case OIDC:
			checkOIDC(p, m)
		case LDAP:
			// An app that signs people in itself over LDAP may have routes of its own to refuse, as an OIDC app may.
			if m.Env != nil || m.SecretUID != nil || len(m.RedirectURIs) > 0 {
				p.add("signIn: ldap takes no redirectUris, env or secretUid")
			}
			checkRefused(p, m.RefusePaths)
			checkLDAP(p, m.LDAP)
		default:
			if m.Env != nil || m.SecretUID != nil || len(m.RedirectURIs) > 0 || len(m.RefusePaths) > 0 {
				p.add("signIn: %s takes no redirectUris, env, secretUid or refusePaths", m.Method)
			}
		}
	}
}

// checkRefused checks the routes an app that signs people in itself has the edge refuse.
func checkRefused(p *problems, refused []string) {
	for _, r := range refused {
		if method, path, ok := SplitRefused(r); !ok || !ownPath(path) || path == "/" || method == "" && strings.Contains(r, " ") {
			p.add("signIn: refusePaths %q: a path on the app's own URL, not all of it, or a method and such a path", r)
		}
	}
}

// checkLDAP checks how an LDAP app takes its directory (#204), when the manifest says.
func checkLDAP(p *problems, e *LDAPEnv) {
	if e == nil {
		return
	}
	names := map[string]bool{}
	for _, n := range e.Names() {
		if n == "" {
			continue
		}
		if !EnvName.MatchString(n) || names[n] {
			p.add("signIn: ldap %q: each a variable's name, once", n)
		}
		names[n] = true
	}
	if e.BaseDN == "" || e.UserDN == "" || e.URL == "" && e.Host == "" {
		p.add("signIn: ldap names at least the base DN, the DN template, and the sign-in's URL or its host")
	}
}

// checkIdentity checks the identity contract an app relies on: one the edge keeps, which it keeps for a guarded app
// only (#236); the sign-in time and the verified mail address only on the contract that has them (#253, #248).
func checkIdentity(p *problems, id *Identity, methods []SignIn) {
	if id == nil {
		return
	}
	if id.Edge != EdgeIdentity && id.Edge != EdgeIdentityAuthTime {
		p.add("identity.edge %q: %s or %s, the identity contracts the edge keeps", id.Edge, EdgeIdentity, EdgeIdentityAuthTime)
	}
	if id.AuthTime && id.Edge != EdgeIdentityAuthTime {
		p.add("identity.authTime: the sign-in time is %s's, not %q's", EdgeIdentityAuthTime, id.Edge)
	}
	if id.Email && id.Edge != EdgeIdentityAuthTime {
		p.add("identity.email: the verified mail address is %s's, not %q's", EdgeIdentityAuthTime, id.Edge)
	}
	if !slices.ContainsFunc(methods, func(m SignIn) bool { return m.Method == Guard }) {
		p.add("identity.edge: the edge keeps it for a guarded app: signIn needs the guard")
	}
}

var (
	// EnvName is an environment variable's name, as Homeward sets one for an app.
	EnvName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)
	// A path on the app's own URL: no other host (//), no way out (..), no query or fragment, no wildcard or pattern.
	appPath = regexp.MustCompile(`^/[A-Za-z0-9._~!&',;=:@%/-]{0,200}$`)
	// The address of one of the app's own apps: a private-use scheme, which RFC 8252 (7.1) wants to hold a dot, and a
	// path, no host.
	appAddress = regexp.MustCompile(`^[a-z][a-z0-9+-]*(\.[a-z0-9+-]+)+:(/|///)[A-Za-z0-9._~!&',;=:@%/-]{0,200}$`)
)

// refusableMethods are the methods a refused route may name: the standard ones an app's API answers.
var refusableMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}

// SplitRefused is a refused route as its method ("" for every method) and its path: "/x" or "PUT /x". ok is false for
// a method Homeward doesn't refuse by name, or anything else that isn't one of the two forms.
func SplitRefused(r string) (method, path string, ok bool) {
	method, path, two := strings.Cut(r, " ")
	if !two {
		return "", r, strings.HasPrefix(r, "/")
	}
	return method, path, slices.Contains(refusableMethods, method) && strings.HasPrefix(path, "/")
}

// ownPath says whether p is a path on the app's own URL, as appPath takes it.
func ownPath(p string) bool {
	return appPath.MatchString(p) && !strings.HasPrefix(p, "//") && !slices.Contains(strings.Split(p, "/"), "..")
}

// checkOIDC checks an OIDC method's redirect addresses, and how the app takes its client (#20; adversarial review round
// 2): a redirect address is a callback path on the app's own URL, which Homeward puts on the app's canonical URL, or
// one of the app's own apps' addresses; never a wildcard, another site or plain HTTP.
func checkOIDC(p *problems, m SignIn) {
	if len(m.RedirectURIs) == 0 {
		p.add("signIn: oidc needs its redirectUris")
	}
	for _, u := range m.RedirectURIs {
		hostless := !strings.Contains(u, "://") || strings.Contains(u, ":///")
		if !ownPath(u) && (!appAddress.MatchString(u) || !hostless || strings.Contains(u, "..")) {
			p.add("signIn: redirectUris %q: a path on the app's own URL, or its own app's address (a scheme with a dot)", u)
		}
	}
	checkRefused(p, m.RefusePaths)
	e := m.Env
	if e == nil {
		return
	}
	names := map[string]bool{}
	for _, n := range e.Names() {
		if n == "" {
			continue
		}
		if !EnvName.MatchString(n) || names[n] {
			p.add("signIn: env %q: each a variable's name, once", n)
		}
		names[n] = true
	}
	if e.ClientID == "" || e.ClientSecretFile == "" || e.Issuer == "" && e.Discovery == "" {
		p.add("signIn: env names at least the client's id, its secret's file, and the issuer or its discovery document")
	}
	if m.SecretUID == nil || *m.SecretUID < 0 {
		p.add("signIn: secretUid: the UID that reads the client's secret")
	}
}

// reserved are the names the platform, the mesh, the web and mail use on a household's domains (#18, adversarial
// review round 2): no app may take one.
var reserved = map[string]string{
	"auth": "platform", "admin": "platform", "home": "platform", // the sign-in, Admin and Home
	"validation": "mesh", // NetBird's check of a custom domain
	"www":        "web",
	"mail":       "mail", "autodiscover": "mail", "mta-sts": "mail",
}

// Reserved says what a name on the household's domains is reserved for: platform, mesh, dns (any name starting with
// "_"), web or mail; "" when it isn't.
func Reserved(name string) string {
	if strings.HasPrefix(name, "_") {
		return "dns"
	}
	return reserved[strings.ToLower(name)]
}

func checkNames(p *problems, n Names) {
	if !idPattern.MatchString(n.Name) {
		p.add("names.name %q: lowercase letters, digits and dashes", n.Name)
	}
	if why := Reserved(n.Name); why != "" {
		p.add("names.name %q is reserved (%s): no app may take it", n.Name, why)
	}
	p.need(n.Service, "names.service")
	if n.Port <= 0 || n.Port > 65535 {
		p.add("names.port: the port the edge sends people to")
	}
	if n.Exposure != "mesh" {
		p.add("names.exposure %q: every app starts on the mesh only", n.Exposure)
	}
}

func checkData(p *problems, data []Data) {
	for _, d := range data {
		if d.What == "" || d.Service == "" || (d.Path == "") == (d.Dump == nil) {
			p.add("data %q: what it is, its service, and a path or a dump", d.What)
		}
		if d.Dump != nil && (len(d.Dump.Command) == 0 || d.Dump.File == "") {
			p.add("data %q: a dump's command and the file it makes", d.What)
		}
		// They reach restic's command line (#22): plain values only.
		if d.Path != "" && !backup.ValidPath(d.Path) {
			p.add("data %q: a plain absolute path", d.What)
		}
		if d.Dump != nil && len(d.Dump.Command) > 0 && !backup.ValidCommand(d.Dump.Command) {
			p.add("data %q: a dump's command of plain arguments, no shell", d.What)
		}
		if d.Dump != nil && d.Dump.File != "" && !backup.ValidFile(d.Dump.File) {
			p.add("data %q: a dump's file, a plain name", d.What)
		}
		// A dump that is backed up can be put back: the app's own command, never one Homeward guesses.
		if d.Dump != nil && d.BackedUp() && !backup.ValidCommand(d.Dump.Restore) {
			p.add("data %q: a dump's restore command, which reads the dump on its standard input, of plain arguments, no shell", d.What)
		}
		if !d.BackedUp() && d.Why == "" {
			p.add("data %q: why it isn't backed up", d.What)
		}
	}
}

// checkVolumes says which backed-up folder isn't exactly one of its service's named volumes in the compose file. Only a
// volume's own root is backed up, never a folder inside it: a folder inside is the app's to replace with a link, which
// restic, as root, would follow out of the volume (#205's review). The agent checks it again against the project it
// reads, and against the engine at every run.
func checkVolumes(p *problems, data []Data, compose []byte) {
	var f struct {
		Services map[string]struct {
			Volumes []yaml.Node `yaml:"volumes"`
		} `yaml:"services"`
		Volumes map[string]*struct {
			Name       string    `yaml:"name"`
			Driver     string    `yaml:"driver"`
			DriverOpts yaml.Node `yaml:"driver_opts"`
			External   yaml.Node `yaml:"external"`
		} `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(compose, &f); err != nil {
		p.add("compose.yaml: %v", err)
		return
	}
	// Every volume is the app's own, as the engine makes it: not another's (external, or a name of its own, which
	// could be another app's or the sign-in's), no other driver, no options, which can bind any folder of the machine
	// (#205's review). The agent checks it again in the project it reads, and the engine's volume at every run.
	for key, v := range f.Volumes {
		if v != nil && (v.Name != "" || (v.Driver != "" && v.Driver != "local") || !v.DriverOpts.IsZero() || !v.External.IsZero()) {
			p.add("compose.yaml: volume %q is the app's own: no name, external, driver or driver_opts", key)
		}
	}
	for _, d := range data {
		if d.Path == "" || !d.BackedUp() {
			continue
		}
		named := false
		for _, v := range f.Services[d.Service].Volumes {
			var source, target string
			switch v.Kind {
			case yaml.ScalarNode: // name:/target[:mode]
				parts := strings.Split(v.Value, ":")
				if len(parts) >= 2 {
					source, target = parts[0], parts[1]
				}
			case yaml.MappingNode:
				var long struct{ Type, Source, Target string }
				if v.Decode(&long) == nil && long.Type == "volume" {
					source, target = long.Source, long.Target
				}
			}
			named = named || (target == d.Path && source != "" && !strings.ContainsAny(source[:1], "/.~$"))
		}
		if !named {
			p.add("data %q: a backed-up path is exactly one of its service's named volumes", d.What)
		}
	}
}

func checkStorage(p *problems, asks []Storage, data []Data) {
	seen := map[string]bool{}
	for i, s := range asks {
		for _, other := range asks[:i] {
			if other.Service == s.Service && storage.Nested(other.Path, s.Path) {
				p.add("storage %q: its path is %q's, or inside it", s.ID, other.ID)
			}
		}
		for _, d := range data {
			if d.Service == s.Service && d.Path != "" && storage.Nested(d.Path, s.Path) {
				p.add("storage %q: its path is the app's own data %q, or inside it", s.ID, d.What)
			}
		}
		if !storage.ID.MatchString(s.ID) || seen[s.ID] || s.What == "" || !text.OneLine(s.What) || s.Service == "" || !storage.ValidTarget(s.Path) {
			p.add("storage %q: an id of its own, what it holds (one line), its service, and an absolute path of plain names", s.ID)
		}
		if s.Access != "" && s.Access != "read-only" && s.Access != "read-write" {
			p.add("storage %q: access read-only (the default) or read-write", s.ID)
		}
		seen[s.ID] = true
	}
}

func checkResources(p *problems, r Resources) {
	if r.MemoryMiB <= 0 {
		p.add("resources.memoryMiB: the memory it needs")
	}
	if r.DiskGiB <= 0 {
		p.add("resources.diskGiB: the disk it needs")
	}
	switch r.GPU.Need {
	case "none":
	case "optional", "required":
		if len(r.GPU.Vendors) == 0 || r.GPU.For == "" {
			p.add("resources.gpu: which makers' GPUs, and what for")
		}
	default:
		p.add("resources.gpu.need %q: none, optional or required", r.GPU.Need)
	}
	for _, v := range r.GPU.Vendors {
		if v != "nvidia" && v != "intel" && v != "amd" {
			p.add("resources.gpu.vendors %q: nvidia, intel or amd", v)
		}
	}
}

func checkExtras(p *problems, extras []Extra) {
	for _, x := range extras {
		ok := idPattern.MatchString(x.ID) && x.Service != "" && x.Why != ""
		switch x.Kind {
		case "network":
		case "device":
			ok = ok && strings.HasPrefix(x.Device, "/dev/")
		case "capability":
			ok = ok && x.Capability != ""
		default:
			ok = false
		}
		if !ok {
			p.add("extras %q: an id, its service, why, and a network, a device or a capability", x.ID)
		}
	}
}

func checkHost(p *problems, h *HostApp) {
	if len(h.Packages) == 0 {
		p.add("host: at least one package")
	}
	for _, pk := range h.Packages {
		if len(pk.Distros) == 0 || !strings.HasPrefix(pk.Repository, "https://") || !strings.HasPrefix(pk.Key, "https://") || pk.Package == "" {
			p.add("host: each package has its distros, its maker's repository and key over https, and its name")
		}
	}
}

// problems gathers everything wrong with one definition, so one load names them all.
type problems []string

func (p *problems) add(format string, args ...any) { *p = append(*p, fmt.Sprintf(format, args...)) }

func (p *problems) need(v, field string) {
	if strings.TrimSpace(v) == "" {
		p.add("%s is required", field)
	}
}

func (p problems) err() error {
	if len(p) == 0 {
		return nil
	}
	return errors.New(strings.Join(slices.Compact(p), "; "))
}
