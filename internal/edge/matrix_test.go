package edge_test

// The edge's request matrix: who asks what, through which listener, and which answer they get, against a real Caddy
// in containers (testdata/compose.yaml, compose project hltest-16-edge). It needs Docker: it runs when
// HOMEWARD_TEST_DOCKER_HOST names the engine to use, and is skipped otherwise. The code under test never sees that
// engine (testenv points DOCKER_HOST at nowhere); only this harness does, explicitly.
//
// The harness copies this test binary into the world's machines and runs it there in a helper's role (TestMain): the
// agent's side of the admin socket, Admin's stub, a browser.

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ArjunRachithcf/homeward/internal/edge"
	"github.com/ArjunRachithcf/homeward/internal/firewall"
	"github.com/ArjunRachithcf/homeward/internal/home"
	"github.com/ArjunRachithcf/homeward/internal/ldaps"
	"github.com/ArjunRachithcf/homeward/internal/ldaps/ldaptest"
	"github.com/ArjunRachithcf/homeward/internal/testenv"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// project is the compose project; HOMEWARD_TEST_EDGE_PROJECT names another (hltest-<ticket>) for a ticket's local
// run.
var project = cmp.Or(os.Getenv("HOMEWARD_TEST_EDGE_PROJECT"), "hltest-16-edge")

// The world (testdata/compose.yaml): the edge on the mesh and the LAN, the edge's user and group, Admin's stub.
const (
	edgeMesh   = "10.216.1.10"
	edgeLAN    = "10.216.2.10"
	edgeUID    = "4100"
	otherUID   = "4242"
	adminSock  = "/run/homeward-admin/admin.sock"
	adminFile  = "/run/homeward-edge/admin.sock"
	credDir    = "/run/credentials/homeward-edge.service"
	helperBin  = "/hl.test"
	signInStub = "10.216.3.10:9000"
	appStub    = "10.216.4.10:8080"
	edgeApps   = "10.216.4.20"
	listener   = "10.216.9.1" // the sign-in listener's address, on the edge machine's loopback
	helperMode = "HLTEST16_HELPER"
	// Home (#21): its user, its socket, and the manager's control socket and database it must never reach.
	homeUID = "4300"
	// The sign-in listener's LDAPS port (#204): its process's user, the stand-in outpost on the sign-in network, an LDAP
	// app's network, and a person who binds there.
	ldapsUID    = "4400"
	ldapsCreds  = "/run/credentials/homeward-ldaps.service"
	outpostStub = "10.216.3.10:3389"
	edgeLDAP    = "10.216.5.20"
	ldapDN      = "cn=lena,ou=users,dc=jellyfin,dc=homerslab"
	ldapPW      = "lena's app password"
	homeSock    = "/run/homeward-home/home.sock"
	controlSock = "/run/homeward/manager.sock"
	managerDB   = "/var/lib/homeward/manager.db"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperMode); mode != "" {
		os.Exit(helper(mode, os.Args[len(os.Args)-1]))
	}
	os.Exit(m.Run())
}

// helper is this binary's role inside the world. arg is the role's one argument, JSON.
func helper(mode, arg string) int {
	ctx := context.Background()
	switch mode {
	case "admin": // the manager's Admin, on its socket for the edge's group
		_ = os.Remove(adminSock)
		ln, err := net.Listen("unix", adminSock)
		if err != nil {
			fmt.Println(err)
			return 1
		}
		_ = os.Chmod(adminSock, 0o660)
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// What an upstream may send that the edge must not pass on as it is: cookies without Secure, and an HSTS
			// of its own that would cover the household's other names.
			w.Header().Add("Set-Cookie", "plain=1; Path=/; HttpOnly")
			w.Header().Add("Set-Cookie", "upper=2; SECURE; Path=/")
			w.Header().Add("Set-Cookie", "last=3; Path=/; Secure")
			w.Header().Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains; preload")
			fmt.Fprintf(w, "Admin, at %s%s", r.Host, ours(r))
		}))
	case "manager": // the manager's control socket and database, for its own user only, as its unit keeps them
		_ = os.Remove(controlSock)
		ln, err := net.Listen("unix", controlSock)
		if err != nil {
			fmt.Println(err)
			return 1
		}
		_ = os.Chmod(controlSock, 0o600)
		if err := os.WriteFile(managerDB, []byte("SQLite format 3\x00"), 0o600); err != nil {
			fmt.Println(err)
			return 1
		}
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "the control socket") }))
	case "home": // Home itself, on its socket for the edge's group, reading its projection
		dir, _ := os.MkdirTemp("", "home")
		p := filepath.Join(dir, "home.json")
		if err := home.Write(p, home.Projection{Household: "The Ferreira household", Home: "https://home.example.test",
			SignIn: &home.SignIn{Issuer: "https://auth.example.test/application/o/homerslab-home/", ClientID: "home", Upstream: "http://" + signInStub},
			Apps:   []home.App{{ID: "bentopdf", Name: "BentoPDF", URL: "https://pdf.example.test", Audience: []string{"admin", "adult"}, Health: "healthy"}}}); err != nil {
			fmt.Println(err)
			return 1
		}
		_ = os.Remove(homeSock)
		ln, err := net.Listen("unix", homeSock)
		if err != nil {
			fmt.Println(err)
			return 1
		}
		_ = os.Chmod(homeSock, 0o660)
		h := home.New(home.Config{Projection: p, ClientSecret: filepath.Join(dir, "none"), Web: fstest.MapFS{"home.html": {Data: []byte("Home")}}})
		_ = http.Serve(ln, h.Handler())
	case "reach": // what this process's user can open of the manager's: Admin's socket, the control socket, the database
		for _, sock := range []string{adminSock, controlSock} {
			if c, err := net.Dial("unix", sock); err != nil {
				fmt.Printf("%s: refused (%v)\n", sock, errors.Unwrap(errors.Unwrap(err)))
			} else {
				c.Close()
				fmt.Printf("%s: opened\n", sock)
			}
		}
		if f, err := os.Open(managerDB); err != nil {
			fmt.Printf("%s: refused (%v)\n", managerDB, errors.Unwrap(err))
		} else {
			f.Close()
			fmt.Printf("%s: opened\n", managerDB)
		}
	case "authentik": // the sign-in's server, on the sign-in network: it says what reached it
		_ = http.ListenAndServe(signInStub, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/outpost.goauthentik.io/auth/caddy": // its embedded outpost, as the guard
				guard(w, r)
				return
			case "/oauth2/auth": // oauth2-proxy, as Kanidm's guard
				kanidmGuard(w, r)
				return
			}
			fmt.Fprintf(w, "Authentik, at %s %s%s%s", r.Host, r.URL.RequestURI(), ours(r), credentials(r))
		}))
	case "app": // a guarded app: it says who the request names, and which cookies reached it
		_ = http.ListenAndServe(appStub, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/cookies" {
				http.SetCookie(w, &http.Cookie{Name: "wide", Value: "1", Domain: "example.test", Path: "/"})
				http.SetCookie(w, &http.Cookie{Name: "WIDE2", Value: "1", Domain: ".EXAMPLE.test", Path: "/"})
				http.SetCookie(w, &http.Cookie{Name: "narrow", Value: "1", Path: "/"})
				w.Header().Add("Set-Cookie", "top=1; Path=/; Domain=test")             // above the household's domain
				w.Header().Add("Set-Cookie", "dotted=1; Path=/; Domain=example.test.") // with a dot at its end
				w.Header().Add("Set-Cookie", "own=1; Path=/; Domain=pdf.example.test") // the app's own name
			}
			var named []string
			for k, v := range r.Header {
				// Every header but the browser's own and those the edge's proxy sets: a forged X-Forwarded-User shows.
				if !slices.Contains([]string{"Cookie", "Accept-Encoding", "User-Agent", "Via", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"}, k) {
					named = append(named, k+"="+strings.Join(v, ","))
				}
			}
			slices.Sort(named)
			// The body, read to its end: only then are the request's trailers known (#309). They follow, when any came.
			_, _ = io.Copy(io.Discard, r.Body)
			var trailers []string
			for k, v := range r.Trailer {
				if len(v) > 0 {
					trailers = append(trailers, k+"="+strings.Join(v, ","))
				}
			}
			slices.Sort(trailers)
			fmt.Fprintf(w, "App, at %s, as [%s], cookies [%s]", r.Host, strings.Join(named, " "), r.Header.Get("Cookie"))
			if len(trailers) > 0 {
				fmt.Fprintf(w, ", trailers [%s]", strings.Join(trailers, " "))
			}
		}))
	case "outpost": // the sign-in's LDAP outpost, on the sign-in network: one account binds
		ln, err := net.Listen("tcp", outpostStub)
		if err != nil {
			fmt.Println(err)
			return 1
		}
		ldaptest.Directory(ln, ldapDN, ldapPW)
	case "ldaps": // the sign-in listener's LDAPS port, as its unit runs it
		return ldaps.Main(ctx, []string{"--name", "auth.example.test", "--cert", ldapsCreds + "/tls.crt", "--key", ldapsCreds + "/tls.key",
			"--upstream", outpostStub, "--listen", listener + ":636"}, os.Stdout)
	case "bind": // an LDAP app's server, binding
		var q bindRequest
		_ = json.Unmarshal([]byte(arg), &q)
		fmt.Print(q.do())
	case "load", "config": // the agent, on the edge's admin socket
		c := edge.NewClient(adminFile)
		if mode == "load" {
			b, _ := io.ReadAll(os.Stdin)
			if err := c.Load(ctx, b); err != nil {
				fmt.Println(err)
				return 1
			}
			return 0
		}
		b, err := c.Config(ctx)
		if err != nil {
			fmt.Println(err)
			return 1
		}
		_, _ = os.Stdout.Write(b)
	case "keys": // any file under the edge's directories that holds a private key
		for _, dir := range []string{"/var/lib/homeward-edge", "/run/homeward-edge"} {
			_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					fmt.Println("unreadable:", p, err)
					return nil
				}
				if b, err := os.ReadFile(p); err == nil && bytes.Contains(b, []byte("PRIVATE KEY")) {
					fmt.Println("holds a key:", p)
				}
				return nil
			})
		}
	case "request": // a browser
		var q request
		_ = json.Unmarshal([]byte(arg), &q)
		fmt.Print(q.do(ctx))
	}
	return 0
}

// person is someone the stub guards know, by their session: a stable id, a username, a name and their groups. Some
// aren't in exactly one role's group, and one has no id.
type person struct {
	id, username, name string
	groups             []string
}

var people = map[string]person{
	"ines": {"ak-uid-6f1c", "ines", "Inês Ferreira", []string{"family", "homerslab-adults"}},
	"rui":  {"ak-uid-02aa", "rui", "Rui Ferreira", []string{"homerslab-admins"}},
	"kiko": {"ak-uid-9b3e", "kiko", "Kiko", []string{"homerslab-kids", "family"}},
	// No role: groups that only look like one, each alone.
	"lena": {"ak-uid-51d0", "lena", "Lena", []string{"homerslab-adults-old", "family"}},
	"theo": {"ak-uid-51d1", "theo", "Theo", []string{"xhomerslab-admins"}},
	"vera": {"ak-uid-51d2", "vera", "Vera", []string{"homerslab-kid"}},
	"ugo":  {"ak-uid-51d3", "ugo", "Ugo", []string{"Homerslab-Kids"}},
	"none": {"ak-uid-77c2", "none", "Nobody", nil},
	// Two roles at once: never one of them by guess.
	"twice": {"ak-uid-3e3e", "twice", "Twice", []string{"homerslab-admins", "homerslab-kids"}},
	// A 2xx without the person's id.
	"anon": {"", "anon", "Anonymous", []string{"homerslab-adults"}},
	// A group named with Authentik's separator in it (#236, review round 1): never a role. Kanidm refuses a comma in a
	// name (TestKanidmsGroupNamesHoldNoComma), so no group can split in its list.
	"pipe": {"ak-uid-51d4", "pipe", "Pipe", []string{"x|homerslab-admins"}},
	// No name: their username stands in; with neither, nobody to show.
	"nameless": {"ak-uid-4a4a", "nameless", "", []string{"homerslab-adults"}},
	"blank":    {"ak-uid-4b4b", "", "", []string{"homerslab-adults"}},
	// The sign-in time the guard names wrongly (#253): twice, with a sign, with a letter, a leading zero, too long.
	"twice-signed": {"ak-uid-5a01", "twice-signed", "Twice Signed", []string{"homerslab-adults"}},
	"minus":        {"ak-uid-5a02", "minus", "Minus", []string{"homerslab-adults"}},
	"lettered":     {"ak-uid-5a03", "lettered", "Lettered", []string{"homerslab-adults"}},
	"zeroed":       {"ak-uid-5a04", "zeroed", "Zeroed", []string{"homerslab-adults"}},
	"long":         {"ak-uid-5a05", "long", "Long", []string{"homerslab-adults"}},
	"untimed":      {"ak-uid-5a06", "untimed", "Untimed", []string{"homerslab-adults"}},
	// The verified mail address (#248): none verified (the mapping names it empty), none named at all, and one the guard
	// names wrongly: twice, with a display name, two in one value.
	"unverified":  {"ak-uid-6b01", "unverified", "Unverified", []string{"homerslab-adults"}},
	"unmailed":    {"ak-uid-6b02", "unmailed", "Unmailed", []string{"homerslab-adults"}},
	"mail-twice":  {"ak-uid-6b03", "mail-twice", "Mail Twice", []string{"homerslab-adults"}},
	"mail-named":  {"ak-uid-6b04", "mail-named", "Mail Named", []string{"homerslab-adults"}},
	"mail-joined": {"ak-uid-6b05", "mail-joined", "Mail Joined", []string{"homerslab-adults"}},
}

// mailOf is the verified mail address the stub guard names for each person (#248), as Homeward's mapping names it:
// each value is one header line, an empty one when their address isn't verified. Anyone not listed has
// <username>@ferreira.family, verified.
var mailOf = map[string][]string{"unverified": {""}, "unmailed": nil, "mail-twice": {"mail-twice@ferreira.family", "eve@evil.test"},
	"mail-named": {"Mail Named <mail-named@ferreira.family>"}, "mail-joined": {"mail-joined@ferreira.family,eve@evil.test"}}

// signedIn is when the stub guard says each person last signed in (#253), as Homeward's mapping names it: Unix seconds,
// as Authentik's auth_time; each value is one header line. Anyone not listed signed in at signedInAt.
const signedInAt = "1763990000"

var signedIn = map[string][]string{"twice-signed": {"1763990000", "1763990001"}, "minus": {"-1763990000"}, "lettered": {"17639900x0"},
	"zeroed": {"01763990000"}, "long": {"1763990000000"}, "untimed": nil}

// guard is the stub of Authentik's embedded outpost: a request with the guard's cookie for someone it knows, at a
// guarded app's name, is let on as them; any other goes to the sign-in.
func guard(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie("authentik_proxy_7f3a")
	var who person
	known := false
	if err == nil && strings.HasSuffix(c.Value, "-session") {
		who, known = people[strings.TrimSuffix(c.Value, "-session")]
	} else if who, known = byCredentials(r); known {
		c = &http.Cookie{Value: who.username + "-session"} // the outpost saves the session it made from them
	}
	if host := r.Header.Get("X-Forwarded-Host"); known && (host == "pdf.example.test" || host == "books.example.test" || host == "club.example.test") {
		if who.id != "" {
			w.Header().Set("X-Authentik-Uid", who.id)
		}
		w.Header().Set("X-Authentik-Username", who.username)
		w.Header().Set("X-Authentik-Name", who.name)
		w.Header().Set("X-Authentik-Email", who.username+"@example.test")
		w.Header().Set("X-Authentik-Groups", strings.Join(who.groups, "|"))
		// Homeward's role mapping (authentik.RoleHeader): the one role group they're in, by its exact name, or none.
		var roles []string
		for _, g := range who.groups {
			if r, ok := map[string]string{"homerslab-admins": "admin", "homerslab-adults": "adult", "homerslab-kids": "kid"}[g]; ok {
				roles = append(roles, r)
			}
		}
		w.Header().Set("X-Authentik-Homerslab-Role", map[bool]string{true: strings.Join(roles, "")}[len(roles) == 1])
		// And when they signed in (authentik.AuthTimeHeader), for every app: the edge tells only the app that asks.
		times, listed := signedIn[who.username]
		if !listed {
			times = []string{signedInAt}
		}
		for _, v := range times {
			w.Header().Add("X-Authentik-Homerslab-Auth-Time", v)
		}
		// And their verified mail address (authentik.EmailHeader), for every app: the edge tells only the app that asks.
		mails, listed := mailOf[who.username]
		if !listed {
			mails = []string{who.username + "@ferreira.family"}
		}
		for _, v := range mails {
			w.Header().Add("X-Authentik-Homerslab-Email", v)
		}
		// The session, refreshed (an expiry has a comma in it), and a second cookie: each reaches the browser whole.
		w.Header().Add("Set-Cookie", "authentik_proxy_7f3a="+c.Value+"; Path=/; Expires=Wed, 21 Oct 2026 07:28:00 GMT; HttpOnly; Secure")
		w.Header().Add("Set-Cookie", "authentik_proxy_7f3a_csrf=c; Path=/; HttpOnly; Secure")
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Redirect(w, r, "https://auth.example.test/application/o/authorize/?client_id=homerslab-bentopdf", http.StatusFound)
}

// kanidmGuard is the stub of oauth2-proxy in front of Kanidm, as its --set-xauthrequest answers: 202, the person's
// sub (a UUID in Kanidm), their preferred username and their groups, comma-separated.
func kanidmGuard(w http.ResponseWriter, r *http.Request) {
	name := ""
	if c, err := r.Cookie("_oauth2_proxy"); err == nil {
		name = c.Value
	} else if who, ok := byCredentials(r); ok {
		name = who.username
	}
	if r.Header.Get("X-Forwarded-Host") == "chores.example.test" {
		if who, ok := people[name]; ok {
			if who.id != "" {
				w.Header().Set("X-Auth-Request-User", "kanidm-"+who.id)
			}
			w.Header().Set("X-Auth-Request-Preferred-Username", who.username)
			w.Header().Set("X-Auth-Request-Email", who.username+"@example.test")
			w.Header().Set("X-Auth-Request-Groups", strings.Join(who.groups, ","))
			w.WriteHeader(http.StatusAccepted)
			return
		}
	}
	w.WriteHeader(http.StatusUnauthorized)
}

// appPassword is the password the stub guards take for anyone in an Authorization header, as Authentik's outpost takes
// a person's app password (Basic) or a token (Bearer): it accepts client_credentials regardless of its provider's
// settings (#273): the edge never passes either header to a guard.
const appPassword = "app-password-of-theirs"

// byCredentials is the person an Authorization header names to a stub guard: Basic with appPassword, or Bearer
// appPassword-<username>.
func byCredentials(r *http.Request) (person, bool) {
	if u, pw, ok := r.BasicAuth(); ok && pw == appPassword {
		who, known := people[u]
		return who, known
	}
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "+appPassword+"-"); ok {
		who, known := people[token]
		return who, known
	}
	return person{}, false
}

// credentials says when an Authorization or Proxy-Authorization header reached the sign-in's server.
func credentials(r *http.Request) string {
	if r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "" {
		return " with credentials"
	}
	return ""
}

// ours are a request's headers whose names say Homeward in any case or spelling, as " [name=value …]": a site that
// isn't an app's shows them, so a row can see none reached it.
func ours(r *http.Request) string {
	var named []string
	for k, v := range r.Header {
		if strings.Contains(strings.ToLower(k), "homerslab") {
			named = append(named, k+"="+strings.Join(v, ","))
		}
	}
	if named == nil {
		return ""
	}
	slices.Sort(named)
	return " [" + strings.Join(named, " ") + "]"
}

// request is one request a browser makes: to an address, with a TLS server name and a Host, for a path ("/" when
// empty).
type request struct {
	Method          string // GET when empty; any other sends {} as JSON
	Addr, SNI, Host string
	Path            string // as sent, escapes and all; "/" when empty
	Plain           bool   // plain HTTP, no TLS
	CA              string
	// Headers are sent as they are, a cookie or a forged identity among them; the answer then also says where it
	// redirects and which cookies it sets.
	Headers map[string]string
	// Raw are headers sent with their names exactly as written, in order, a name more than once among them: Go's
	// client would otherwise write each name in its canonical form, once.
	Raw [][2]string
	// H2 asks for HTTP/2, where every name is in lower case.
	H2 bool
	// Target is a plain HTTP request's target, written on the wire as it is (an absolute-form one, say): Go's client
	// never sends some of them.
	Target string
	// Trailers are sent after a body, as POST: in the chunked body's trailer section over HTTP/1.1, in a trailing
	// HEADERS frame over HTTP/2 (#309). They are declared in a Trailer header first, as Go's client does, unless
	// Undeclared: then they are written by hand, with a Trailer header naming only Declare (none when it's empty).
	Trailers   [][2]string
	Undeclared bool
	Declare    []string
}

// bindRequest is one LDAP bind an app's server makes: to an address, over TLS with a server name (checked against the
// test's CA) or plain, as a DN with a password.
type bindRequest struct {
	Addr, SNI, CA string
	Plain         bool
	DN, Password  string
}

func (q bindRequest) do() string {
	var c net.Conn
	var err error
	d := &net.Dialer{Timeout: 3 * time.Second}
	if q.Plain {
		c, err = d.Dial("tcp", q.Addr)
	} else {
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM([]byte(q.CA))
		c, err = tls.DialWithDialer(d, "tcp", q.Addr, &tls.Config{ServerName: q.SNI, RootCAs: roots})
	}
	if err != nil {
		return "error: " + err.Error()
	}
	defer c.Close()
	if err := ldaptest.Bind(c, q.DN, q.Password); err != nil {
		return "error: " + err.Error()
	}
	return "bound"
}

// shownHeaders are the answer's headers a row may look at, after its status and body.
var shownHeaders = []string{"Location", "Strict-Transport-Security", "Set-Cookie"}

func (q request) do(ctx context.Context) string {
	if q.Target != "" {
		return q.raw(ctx)
	}
	if len(q.Trailers) > 0 && q.Undeclared {
		if q.H2 {
			return q.trailersH2(ctx)
		}
		return q.trailersH1(ctx)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(q.CA))
	tr := &http.Transport{
		DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, n, q.Addr)
		},
		TLSClientConfig:   &tls.Config{ServerName: q.SNI, RootCAs: roots},
		ForceAttemptHTTP2: q.H2,
	}
	scheme := "https"
	if q.Plain {
		scheme = "http"
	}
	req, _ := http.NewRequestWithContext(ctx, cmp.Or(q.Method, "GET"), scheme+"://"+q.Host+"/", nil)
	if q.Method != "" && q.Method != "GET" {
		req.Body, req.ContentLength = io.NopCloser(strings.NewReader("{}")), 2
		req.Header.Set("Content-Type", "application/json")
	}
	if len(q.Trailers) > 0 { // declared: Go's client names them in a Trailer header, and sends them after the body
		req.Method, req.ContentLength, req.Trailer = "POST", -1, http.Header{}
		for _, h := range q.Trailers {
			req.Trailer[http.CanonicalHeaderKey(h[0])] = nil
		}
		req.Body = &trailing{r: strings.NewReader("{}"), trailer: req.Trailer, values: q.Trailers}
	}
	if q.Path != "" {
		req.URL.Opaque = "//" + q.Host + q.Path // sent exactly as written
	}
	req.Host = q.Host
	for k, v := range q.Headers {
		req.Header.Set(k, v)
	}
	for _, h := range q.Raw {
		req.Header[h[0]] = append(req.Header[h[0]], h[1])
	}
	// A redirect is an answer to look at, never followed.
	client := &http.Client{Transport: tr, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "error: " + err.Error()
	}
	defer resp.Body.Close()
	if q.H2 && resp.ProtoMajor != 2 {
		return "error: answered over " + resp.Proto + ", not HTTP/2"
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
	out := fmt.Sprintf("%d %s", resp.StatusCode, b)
	for _, h := range shownHeaders {
		for _, v := range resp.Header.Values(h) {
			out += "\n" + h + ": " + v
		}
	}
	return out
}

func TestTheEdgesRequestMatrix(t *testing.T) {
	testenv.Isolate(t)
	engine := os.Getenv("HOMEWARD_TEST_DOCKER_HOST")
	if engine == "" {
		t.Skip("set HOMEWARD_TEST_DOCKER_HOST to the engine for the matrix's containers")
	}
	ca, chain, key := testCA(t)
	w := up(t, engine, chain, key)

	cfg := edge.Config{AdminSocket: adminFile, Storage: "/var/lib/homeward-edge", Listen: []netip.Addr{netip.MustParseAddr(edgeMesh)},
		Port: 443, Certificates: []edge.Certificate{{Domain: "example.test", CertFile: credDir + "/tls-example.test.crt", KeyFile: credDir + "/tls-example.test.key"}},
		Admin: &edge.Site{Name: "admin.example.test", Upstream: adminSock}, SignIn: &edge.Site{Name: "auth.example.test", Dial: signInStub},
		Home: &edge.Site{Name: "home.example.test", Upstream: homeSock},
		Apps: []edge.App{{Name: "pdf.example.test", Dial: appStub, Guard: edge.AuthentikGuard(signInStub)},
			{Name: "books.example.test", Dial: appStub, Guard: edge.AuthentikGuard(signInStub), AuthTime: true},
			{Name: "club.example.test", Dial: appStub, Guard: edge.AuthentikGuard(signInStub), Email: true},
			// It asks for the verified mail address too (#248): oauth2-proxy's answer can't say one is, so it's never told.
			{Name: "chores.example.test", Dial: appStub, Guard: edge.KanidmGuard(signInStub), Email: true},
			{Name: "recipes.example.test", Dial: appStub, SignsIn: true,
				Refused: []string{"/api/auth/token", "PUT /api/users", "POST /api/users/register"}}},
		SignInListen: netip.MustParseAddr(listener)}
	want, err := edge.Render(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(from string, q request) string {
		t.Helper()
		q.CA = ca
		b, _ := json.Marshal(q)
		return w.helper(t, from, "", "request", nil, string(b))
	}

	t.Run("claim (#81): Caddy answers a request no route matches with an empty 200", func(t *testing.T) {
		// Reported, not verified (spec: Testing Decisions): why the edge's last route answers 421.
		var c map[string]any
		_ = json.Unmarshal(want, &c)
		srv := c["apps"].(map[string]any)["http"].(map[string]any)["servers"].(map[string]any)["mesh"].(map[string]any)
		routes := srv["routes"].([]any)
		srv["routes"] = routes[:len(routes)-1] // without the catch-all
		b, _ := json.Marshal(c)
		w.load(t, b)
		got := ask("phone", request{Addr: edgeMesh + ":443", SNI: "films.example.test", Host: "films.example.test"})
		t.Logf("a name no route matches, without the catch-all: %q", got)
		if got != "200 " {
			t.Errorf("the claim doesn't hold: %q", got)
		}
	})

	w.load(t, want)
	toMesh := request{Addr: edgeMesh + ":443", SNI: "admin.example.test", Host: "admin.example.test"}
	t.Run("control: without the firewall table, a LAN host routing the mesh's addresses through the edge reaches Admin", func(t *testing.T) {
		// So the row below is red without the table: the route is real.
		if got := ask("laptop-on-the-lan", toMesh); !strings.HasPrefix(got, "200 Admin") {
			t.Fatalf("the LAN host's route to the mesh address: %q", got)
		}
	})
	toApp := request{Addr: appStub, Host: "pdf.example.test", Plain: true, Headers: map[string]string{"X-Authentik-Username": "ines-the-admin", "Remote-User": "ines-the-admin"}}
	t.Run("control: without the firewall table, a local unprivileged process reaches the app's upstream, its forged identity with it", func(t *testing.T) {
		// So the row below is red without the table: the app would believe the header.
		if got := w.helper(t, "edge", otherUID+":"+otherUID, "request", nil, toJSON(toApp)); !strings.Contains(got, "X-Authentik-Username=ines-the-admin") {
			t.Fatalf("a local process, straight to the app: %q", got)
		}
	})
	w.firewall(t)
	t.Run("a local unprivileged process connects to the app's upstream with a forged identity header: refused before the app sees anything (#82)", func(t *testing.T) {
		if got := w.helper(t, "edge", otherUID+":"+otherUID, "request", nil, toJSON(toApp)); !strings.HasPrefix(got, "error: ") || strings.Contains(got, "App,") {
			t.Errorf("a local process, straight to the app: %q", got)
		}
	})
	t.Run("the agent's configuration is what the edge runs, and holds no key", func(t *testing.T) {
		got := w.helper(t, "edge", "0:"+edgeUID, "config", nil, "")
		if !edge.Same([]byte(got), want) {
			t.Errorf("GET /config/ = %s", got)
		}
		for _, bad := range []string{"PRIVATE KEY", "load_pem", "BEGIN"} {
			if strings.Contains(got, bad) {
				t.Errorf("GET /config/ shows %q", bad)
			}
		}
	})

	for _, row := range []struct {
		name     string
		from     string
		q        request
		want     string   // the answer's start
		wants    []string // lines the answer has too
		notWants string
	}{
		{name: "Admin's name, from the mesh: Admin, with a valid certificate", from: "phone",
			q: request{Addr: edgeMesh + ":443", SNI: "admin.example.test", Host: "admin.example.test"}, want: "200 Admin, at admin.example.test"},
		{name: "a name that isn't on this node, from the mesh: 421", from: "phone",
			q: request{Addr: edgeMesh + ":443", SNI: "photos.example.test", Host: "photos.example.test"}, want: "421 "},
		{name: "Admin's connection, reused for a name that isn't on this node: 421", from: "phone",
			q: request{Addr: edgeMesh + ":443", SNI: "admin.example.test", Host: "photos.example.test"}, want: "421 "},
		{name: "another name's connection, reused for Admin on this node: Admin (coalescing on the mesh)", from: "phone",
			q: request{Addr: edgeMesh + ":443", SNI: "photos.example.test", Host: "admin.example.test"}, want: "200 Admin"},
		{name: "a name outside the household's domains: no certificate, no answer", from: "phone",
			q: request{Addr: edgeMesh + ":443", SNI: "admin.other.test", Host: "admin.other.test"}, want: "error: ", notWants: "Admin"},
		{name: "plain HTTP on the household's port: never Admin", from: "phone",
			q: request{Addr: edgeMesh + ":443", Host: "admin.example.test", Plain: true}, want: "400 ", notWants: "Admin"},

		// HTTPS only (#64): port 80 redirects to HTTPS on the same name, and proxies nothing.
		{name: "Admin's name over plain HTTP on port 80: a redirect to HTTPS on the same name and path, never Admin", from: "phone",
			q:    request{Addr: edgeMesh + ":80", Host: "admin.example.test", Path: "/apps/photos?tab=people", Plain: true},
			want: "308 ", wants: []string{"\nLocation: https://admin.example.test/apps/photos?tab=people"}, notWants: "Admin,"},
		{name: "Admin's name over plain HTTP on port 80, with its port: the same redirect", from: "phone",
			q:    request{Addr: edgeMesh + ":80", Host: "admin.example.test:80", Plain: true},
			want: "308 ", wants: []string{"\nLocation: https://admin.example.test/"}, notWants: "Admin,"},
		{name: "a name that isn't on this node, over port 80: 421, no redirect", from: "phone",
			q: request{Addr: edgeMesh + ":80", Host: "photos.example.test", Plain: true}, want: "421 ", notWants: "Location"},
		{name: "a name outside the household's domains, over port 80: 421, never a redirect to it", from: "phone",
			q: request{Addr: edgeMesh + ":80", Host: "evil.other.test", Plain: true}, want: "421 ", notWants: "Location"},
		{name: "an origin-form target on the wire, over port 80: the same-name redirect", from: "phone",
			q:    request{Addr: edgeMesh + ":80", Host: "admin.example.test", Target: "/apps?x=1", Plain: true},
			want: "308 ", wants: []string{"\nLocation: https://admin.example.test/apps?x=1"}},
		{name: "an opaque absolute-form target, http:@evil, over port 80: 421, never a Location at another host", from: "phone",
			q: request{Addr: edgeMesh + ":80", Host: "admin.example.test", Target: "http:@evil.test", Plain: true}, want: "421 ", notWants: "Location"},
		{name: "an opaque absolute-form target, http:evil/x, over port 80: 421, never a Location at another host", from: "phone",
			q: request{Addr: edgeMesh + ":80", Host: "admin.example.test", Target: "http:evil.test/x", Plain: true}, want: "421 ", notWants: "Location"},
		{name: "a redirect sets no HSTS: browsers ignore it over HTTP", from: "phone",
			q: request{Addr: edgeMesh + ":80", Host: "admin.example.test", Plain: true}, want: "308 ", notWants: "Strict-Transport-Security"},
		{name: "port 80 from the LAN, at the edge's LAN address: nothing listens", from: "laptop-on-the-lan",
			q: request{Addr: edgeLAN + ":80", Host: "admin.example.test", Plain: true}, want: "error: ", notWants: "Location"},
		{name: "port 80 from the LAN, at the mesh address routed through the edge's machine: the firewall table drops it", from: "laptop-on-the-lan",
			q: request{Addr: edgeMesh + ":80", Host: "admin.example.test", Plain: true}, want: "error: ", notWants: "Location"},

		// HSTS on every Homeward name, a year, without includeSubDomains or preload: the household's domain may carry
		// sites that aren't Homeward's. Admin's own HSTS is replaced, not passed on.
		{name: "Admin over HTTPS: HSTS for a year, for its name only", from: "phone",
			q: request{Addr: edgeMesh + ":443", SNI: "admin.example.test", Host: "admin.example.test"}, want: "200 Admin",
			wants: []string{"\nStrict-Transport-Security: max-age=31536000\n"}, notWants: "includeSubDomains"},
		{name: "a name that isn't on this node: no HSTS for it", from: "phone",
			q: request{Addr: edgeMesh + ":443", SNI: "photos.example.test", Host: "photos.example.test"}, want: "421 ", notWants: "Strict-Transport-Security"},

		// Every cookie through the edge is Secure (#64), whatever the upstream sent.
		{name: "Admin's cookies through the edge: each Secure, once", from: "phone",
			q: request{Addr: edgeMesh + ":443", SNI: "admin.example.test", Host: "admin.example.test"}, want: "200 Admin",
			wants: []string{"\nSet-Cookie: plain=1; Path=/; HttpOnly; Secure", "\nSet-Cookie: upper=2; Path=/; Secure", "\nSet-Cookie: last=3; Path=/; Secure"}},
		{name: "Admin's name, from the LAN, at the edge's LAN address: nothing listens", from: "laptop-on-the-lan",
			q: request{Addr: edgeLAN + ":443", SNI: "admin.example.test", Host: "admin.example.test"}, want: "error: ", notWants: "Admin"},
		{name: "Admin's name, from the LAN, at the mesh address routed through the edge's machine: the firewall table drops it",
			from: "laptop-on-the-lan", q: toMesh, want: "error: ", notWants: "Admin"},
		{name: "the sign-in, from the mesh: the provider, at its own name", from: "phone",
			q:    request{Addr: edgeMesh + ":443", SNI: "auth.example.test", Host: "auth.example.test", Path: "/if/flow/homerslab-sign-in/"},
			want: "200 Authentik, at auth.example.test /if/flow/homerslab-sign-in/"},
		{name: "the sign-in, from the LAN at the mesh address: dropped", from: "laptop-on-the-lan",
			q: request{Addr: edgeMesh + ":443", SNI: "auth.example.test", Host: "auth.example.test"}, want: "error: ", notWants: "Authentik"},
	} {
		t.Run(row.name, func(t *testing.T) {
			got := ask(row.from, row.q) + "\n"
			if !strings.HasPrefix(got, row.want) || (row.notWants != "" && strings.Contains(got, row.notWants)) {
				t.Errorf("%s asks %+v: %q, want %q…", row.from, row.q.Host, got, row.want)
			}
			for _, want := range row.wants {
				if !strings.Contains(got, want) {
					t.Errorf("%s asks %+v: %q, want it to have %q", row.from, row.q.Host, got, want)
				}
			}
			if strings.Contains(got, "\nSet-Cookie: ") {
				for _, line := range strings.Split(got, "\n") {
					if c, ok := strings.CutPrefix(line, "Set-Cookie: "); ok && !secure(c) {
						t.Errorf("a cookie through the edge without Secure: %q", c)
					}
				}
			}
		})
	}

	// A guarded app (#19): the guard is asked first, the client's identity never reaches the app, nor the guard's cookie,
	// nor a cookie the app sets for the whole household domain (#83).
	signedIn := map[string]string{"Cookie": "authentik_proxy_7f3a=ines-session; theme=dark",
		"X-Authentik-Username": "ines-the-admin", "Remote-User": "ines-the-admin", "X-Forwarded-User": "ines-the-admin"}
	app := func(path string, headers map[string]string) request {
		return request{Addr: edgeMesh + ":443", SNI: "pdf.example.test", Host: "pdf.example.test", Path: path, Headers: headers}
	}
	for _, row := range []struct {
		name            string
		q               request
		wants, notWants []string
	}{
		{name: "without the guard's cookie: a redirect to the sign-in, never the app", q: app("/", map[string]string{"X-Authentik-Username": "ines-the-admin"}),
			wants: []string{"302 ", "Location: https://auth.example.test/application/o/authorize/"}, notWants: []string{"App,"}},
		{name: "signed in, with a forged identity: the app sees only the guard's person", q: app("/", signedIn),
			wants:    []string{"200 App, at pdf.example.test, as [X-Homerslab-Name=Inês Ferreira X-Homerslab-Person=ak-uid-6f1c X-Homerslab-Role=adult]"},
			notWants: []string{"ines-the-admin", "Remote-User"}},
		{name: "signed in: the app gets the household's cookies but never the guard's", q: app("/", signedIn),
			wants: []string{"cookies [theme=dark]\n"}, notWants: []string{"cookies [authentik_proxy", "dark; authentik_proxy"}},
		{name: "a cookie the app sets for the household's domain never reaches the browser; its own name's does", q: app("/cookies", signedIn),
			wants: []string{"narrow=1", "own=1"}, notWants: []string{"wide=1", "WIDE2=1", "top=1", "dotted=1"}},
		{name: "the guard's refreshed cookies reach the browser, each whole", q: app("/", signedIn),
			wants: []string{"\nSet-Cookie: authentik_proxy_7f3a=ines-session; Path=/; Expires=Wed, 21 Oct 2026 07:28:00 GMT; HttpOnly; Secure\n",
				"\nSet-Cookie: authentik_proxy_7f3a_csrf=c; Path=/; HttpOnly; Secure"}},
		{name: "the provider's own paths go to the provider, never the app", q: app("/outpost.goauthentik.io/callback?X-authentik-auth-callback=true", signedIn),
			wants: []string{"200 Authentik, at pdf.example.test /outpost.goauthentik.io/callback"}, notWants: []string{"App,"}},
		// #273: an app password, or a token, in an Authorization header would open the app with no passkey, through the
		// provider's client_credentials grant, which the outpost accepts regardless of its provider's settings. The edge
		// never passes it to the guard, in any spelling or protocol, nor to the provider's own paths, where the outpost
		// would make a session of it; the app itself still gets the client's own.
		{name: "Basic with an app password and no cookie: a redirect to the sign-in, never the app", q: app("/", map[string]string{"Authorization": basicOf("ines")}),
			wants: []string{"302 ", "Location: https://auth.example.test/application/o/authorize/"}, notWants: []string{"App,", "authentik_proxy_7f3a=ines-session"}},
		{name: "Basic in lower case and in odd case: never the app", q: request{Addr: edgeMesh + ":443", SNI: "pdf.example.test", Host: "pdf.example.test", Path: "/",
			Raw: [][2]string{{"authorization", basicOf("ines")}, {"AUTHORIZATION", basicOf("rui")}, {"aUtHoRiZaTiOn", basicOf("kiko")}}},
			wants: []string{"302 "}, notWants: []string{"App,", "-session"}},
		{name: "Basic over HTTP/2: never the app", q: request{Addr: edgeMesh + ":443", SNI: "pdf.example.test", Host: "pdf.example.test", Path: "/", H2: true,
			Headers: map[string]string{"Authorization": basicOf("ines")}},
			wants: []string{"302 "}, notWants: []string{"App,", "-session"}},
		{name: "a bearer token and no cookie: never the app", q: app("/", map[string]string{"Authorization": "Bearer " + appPassword + "-ines"}),
			wants: []string{"302 "}, notWants: []string{"App,", "-session"}},
		{name: "Basic at the guard's own endpoint, asked directly: no session of it", q: app("/outpost.goauthentik.io/auth/caddy",
			map[string]string{"Authorization": basicOf("ines"), "Proxy-Authorization": basicOf("ines")}),
			wants: []string{"302 "}, notWants: []string{"-session", "App,"}},
		{name: "Basic at the provider's start, over HTTP/2: no credentials reach the provider", q: request{Addr: edgeMesh + ":443", SNI: "pdf.example.test",
			Host: "pdf.example.test", Path: "/outpost.goauthentik.io/start?rd=https%3A%2F%2Fpdf.example.test%2F", H2: true,
			Headers: map[string]string{"Authorization": basicOf("ines"), "Proxy-Authorization": basicOf("ines")}},
			wants: []string{"Authentik, at pdf.example.test /outpost.goauthentik.io/start"}, notWants: []string{"with credentials", "App,"}},
		{name: "signed in, with the app's own Authorization: the app gets it unchanged", q: app("/", map[string]string{"Cookie": signedIn["Cookie"],
			"Authorization": "Basic YXBpLWNsaWVudDphcGkta2V5"}),
			wants: []string{"200 App, at pdf.example.test, as [Authorization=Basic YXBpLWNsaWVudDphcGkta2V5 X-Homerslab-Name=Inês Ferreira X-Homerslab-Person=ak-uid-6f1c X-Homerslab-Role=adult]"}},
		{name: "signed in over HTTP/2, with the app's own bearer token: the app gets it unchanged", q: request{Addr: edgeMesh + ":443", SNI: "pdf.example.test",
			Host: "pdf.example.test", Path: "/", H2: true, Headers: map[string]string{"Cookie": signedIn["Cookie"], "Authorization": "Bearer the-apps-own-token"}},
			wants: []string{"200 App, at pdf.example.test, as [Authorization=Bearer the-apps-own-token X-Homerslab-Name=Inês Ferreira"}},
	} {
		t.Run("a guarded app, "+row.name, func(t *testing.T) {
			got := ask("phone", row.q)
			for _, want := range row.wants {
				if !strings.Contains(got, want) {
					t.Errorf("%q, want %q", got, want)
				}
			}
			for _, bad := range row.notWants {
				if strings.Contains(got, bad) {
					t.Errorf("%q has %q", got, bad)
				}
			}
		})
	}

	// Kanidm's guard too (#273): oauth2-proxy never gets a client's Authorization header from the edge.
	for _, row := range []struct{ name, auth string }{{"Basic", basicOf("ines")}, {"a bearer token", "Bearer " + appPassword + "-ines"}} {
		t.Run("Kanidm's guard, "+row.name+" and no cookie: never the app", func(t *testing.T) {
			got := ask("phone", request{Addr: edgeMesh + ":443", SNI: "chores.example.test", Host: "chores.example.test", Path: "/",
				Headers: map[string]string{"Authorization": row.auth}})
			if strings.Contains(got, "App,") || !strings.HasPrefix(got, "401 ") && !strings.HasPrefix(got, "302 ") {
				t.Errorf("%q, want the guard's refusal", got)
			}
		})
	}

	// The identity contract homerslab-v1 (#236): a guarded app learns who someone is only from X-HomersLab-Person (the
	// provider's stable id), X-HomersLab-Name and X-HomersLab-Role, which the edge sets from the guard's answer, the same
	// for Authentik and for Kanidm behind oauth2-proxy. The role comes from exactly one role group; anything else is
	// refused, never taken for an adult. No provider's own header reaches the app.
	for _, idp := range []struct {
		name, host, cookie, prefix string
	}{
		{"Authentik", "pdf.example.test", "authentik_proxy_7f3a=%s-session", "ak-uid-"},
		{"Kanidm", "chores.example.test", "_oauth2_proxy=%s", "kanidm-ak-uid-"},
	} {
		as := func(who string) request {
			return request{Addr: edgeMesh + ":443", SNI: idp.host, Host: idp.host, Headers: map[string]string{"Cookie": fmt.Sprintf(idp.cookie, who)}}
		}
		for _, row := range []struct {
			who, want string
		}{
			{"ines", "200 App, at " + idp.host + ", as [X-Homerslab-Name=%s X-Homerslab-Person=%s6f1c X-Homerslab-Role=adult]"},
			{"rui", "200 App, at " + idp.host + ", as [X-Homerslab-Name=%s X-Homerslab-Person=%s02aa X-Homerslab-Role=admin]"},
			{"kiko", "200 App, at " + idp.host + ", as [X-Homerslab-Name=%s X-Homerslab-Person=%s9b3e X-Homerslab-Role=kid]"},
			{"lena", "403 "}, // groups that only look like a role's
			{"theo", "403 "},
			{"vera", "403 "},
			{"ugo", "403 "},
			{"pipe", "403 "},  // a group's name with a separator in it
			{"none", "403 "},  // no group at all
			{"twice", "403 "}, // two roles
			{"anon", "403 "},  // no stable id
			{"nameless", "200 App, at " + idp.host + ", as [X-Homerslab-Name=%s X-Homerslab-Person=%s4a4a X-Homerslab-Role=adult]"},
			{"blank", "403 "}, // nobody to show
		} {
			t.Run(idp.name+"'s guard, "+row.who+": "+row.want[:3], func(t *testing.T) {
				want := row.want
				if strings.Contains(want, "%s") {
					name := people[row.who].name
					if idp.name == "Kanidm" || name == "" { // oauth2-proxy names no display name: the preferred username
						name = people[row.who].username
					}
					want = fmt.Sprintf(want, name, idp.prefix)
				}
				got := ask("phone", as(row.who))
				if !strings.HasPrefix(got, want) || strings.HasPrefix(want, "403") && strings.Contains(got, "App,") {
					t.Errorf("%q, want %q", got, want)
				}
			})
		}
		// Every spelling of a forged identity, Homeward's and every provider's: names in any case, with underscores or
		// dots for dashes (an app behind CGI, WSGI or PHP reads X_HomersLab_Role as X-HomersLab-Role), and a name twice.
		// Caddy itself already drops a name with an underscore or a dot before the upstream, so these rows hold without
		// the edge's deletes of those spellings; TestEverySiteDeletesHomersLabsOwnHeaders pins that second layer.
		forged := [][2]string{
			{"X-HomersLab-Person", "forged"}, {"x-homerslab-person", "forged"}, {"X-HOMERSLAB-ROLE", "admin"}, {"X-HomersLab-Role", "admin"},
			{"X-HomersLab-Role", "admin"}, {"X_HomersLab_Role", "admin"}, {"x_homerslab-person", "forged"}, {"X-Homerslab_Name", "forged"},
			{"X-HomersLab-Anything", "forged"}, {"X-Authentik-Uid", "forged"}, {"x-authentik-groups", "homerslab-admins"},
			{"X_Authentik_Groups", "homerslab-admins"}, {"X-Auth-Request-User", "forged"}, {"X-Auth-Request-Groups", "homerslab-admins"},
			{"x_auth_request_groups", "homerslab-admins"}, {"X-Forwarded-User", "forged"}, {"X_Forwarded_User", "forged"},
			{"X.HomersLab.Role", "admin"}, {"x.homerslab_person", "forged"}, {"X.Authentik.Groups", "homerslab-admins"}, {"x.forwarded.user", "forged"},
			{"X-Forwarded-Groups", "homerslab-admins"}, {"Remote-User", "forged"}, {"remote_user", "forged"}, {"X-Remote-User", "forged"},
		}
		withForged := func(who string, h2 bool) request {
			q := as(who)
			q.Raw, q.H2 = forged, h2
			return q
		}
		for _, row := range []struct {
			name string
			q    request
			want string
		}{
			{"signed in as an adult, with every forged spelling: the app sees only what the edge set",
				withForged("ines", false), "200 App, at " + idp.host + ", as [X-Homerslab-Name="},
			{"the same over HTTP/2", withForged("ines", true), "200 App, at " + idp.host + ", as [X-Homerslab-Name="},
			{"signed in with no role, claiming to be an admin: refused", withForged("none", false), "403 "},
		} {
			t.Run(idp.name+"'s guard, "+row.name, func(t *testing.T) {
				got := ask("phone", row.q)
				if !strings.HasPrefix(got, row.want) {
					t.Errorf("%q, want %q", got, row.want)
				}
				_, named, _ := strings.Cut(got, ", as [")
				named, _, _ = strings.Cut(named, "]")
				if strings.Contains(got, "forged") || strings.Contains(got, "Role=admin") || strings.Count(named, "=") > 3 {
					t.Errorf("a forged identity reached the app: %q", got)
				}
			})
		}
	}
	// The sign-in time (#253): books.example.test's manifest asks for it (homerslab-v2), pdf.example.test's doesn't. The
	// edge sets X-HomersLab-Auth-Time from the guard's answer, one value of digits, for the app that asks alone; a
	// client's own, in any spelling, never reaches either, and a value the guard names wrongly is none.
	timeAs := func(host, who string, raw ...[2]string) request {
		return request{Addr: edgeMesh + ":443", SNI: host, Host: host, Headers: map[string]string{"Cookie": "authentik_proxy_7f3a=" + who + "-session"}, Raw: raw}
	}
	forgedTime := [][2]string{{"X-HomersLab-Auth-Time", "9999999999"}, {"x-homerslab-auth-time", "9999999999"}, {"X-HOMERSLAB-AUTH-TIME", "9999999999"},
		{"X_HomersLab_Auth_Time", "9999999999"}, {"X.HomersLab.Auth.Time", "9999999999"}, {"X-Authentik-Homerslab-Auth-Time", "9999999999"}}
	inesAt := "[X-Homerslab-Auth-Time=" + signedInAt + " X-Homerslab-Name=Inês Ferreira X-Homerslab-Person=ak-uid-6f1c X-Homerslab-Role=adult]"
	untold := func(name, id string) string {
		return "200 App, at books.example.test, as [X-Homerslab-Name=" + name + " X-Homerslab-Person=" + id + " X-Homerslab-Role=adult]"
	}
	for _, row := range []struct {
		name string
		q    request
		want string
	}{
		{"the app that asks: told when the person signed in, from the guard", timeAs("books.example.test", "ines"), "200 App, at books.example.test, as " + inesAt},
		{"the app that asks, with a forged sign-in time in every spelling: only the guard's", timeAs("books.example.test", "ines", forgedTime...),
			"200 App, at books.example.test, as " + inesAt},
		{"the same over HTTP/2", func() request { q := timeAs("books.example.test", "ines", forgedTime...); q.H2 = true; return q }(),
			"200 App, at books.example.test, as " + inesAt},
		{"the app that doesn't ask: never told", timeAs("pdf.example.test", "ines"),
			"200 App, at pdf.example.test, as [X-Homerslab-Name=Inês Ferreira X-Homerslab-Person=ak-uid-6f1c X-Homerslab-Role=adult]"},
		{"the app that doesn't ask, with a forged sign-in time in every spelling: none reaches it", timeAs("pdf.example.test", "ines", forgedTime...),
			"200 App, at pdf.example.test, as [X-Homerslab-Name=Inês Ferreira X-Homerslab-Person=ak-uid-6f1c X-Homerslab-Role=adult]"},
		{"the guard names it twice: none", timeAs("books.example.test", "twice-signed"), untold("Twice Signed", "ak-uid-5a01")},
		{"the guard names it with a sign: none", timeAs("books.example.test", "minus"), untold("Minus", "ak-uid-5a02")},
		{"the guard names it with a letter: none", timeAs("books.example.test", "lettered"), untold("Lettered", "ak-uid-5a03")},
		{"the guard names it with a leading zero: none", timeAs("books.example.test", "zeroed"), untold("Zeroed", "ak-uid-5a04")},
		{"the guard names one too long: none", timeAs("books.example.test", "long"), untold("Long", "ak-uid-5a05")},
		{"the guard names none, and the client sends one: none", timeAs("books.example.test", "untimed", forgedTime...), untold("Untimed", "ak-uid-5a06")},
		{"no role, claiming a sign-in time: refused", timeAs("books.example.test", "none", forgedTime...), "403 "},
	} {
		t.Run("the sign-in time, "+row.name, func(t *testing.T) {
			got := ask("phone", row.q)
			if !strings.HasPrefix(got, row.want) || strings.Contains(got, "9999999999") {
				t.Errorf("%q, want %q", got, row.want)
			}
		})
	}
	// The verified mail address (#248): club.example.test's manifest asks for it (homerslab-v2), pdf.example.test's and
	// books.example.test's don't, and chores.example.test's guard (Kanidm's) can't vouch for one. The edge sets
	// X-HomersLab-Email from the guard's answer, one plain address, for the app that asks alone; a client's own, in any
	// spelling, or any other provider's header naming an address, never reaches any of them; an address the guard
	// names wrongly is none, and one it doesn't name as verified is absent, never empty.
	forgedMail := [][2]string{{"X-HomersLab-Email", "eve@evil.test"}, {"x-homerslab-email", "eve@evil.test"}, {"X-HOMERSLAB-EMAIL", "eve@evil.test"},
		{"X_HomersLab_Email", "eve@evil.test"}, {"X.HomersLab.Email", "eve@evil.test"}, {"X-Homerslab_Email", "eve@evil.test"},
		{"X-Authentik-Homerslab-Email", "eve@evil.test"}, {"X-Authentik-Email", "eve@evil.test"}, {"X-Forwarded-Email", "eve@evil.test"},
		{"X-Auth-Request-Email", "eve@evil.test"}, {"X-Email", "eve@evil.test"}, {"Remote-Email", "eve@evil.test"}}
	inesMailed := "[X-Homerslab-Email=ines@ferreira.family X-Homerslab-Name=Inês Ferreira X-Homerslab-Person=ak-uid-6f1c X-Homerslab-Role=adult]"
	unmailed := func(name, id string) string {
		return "200 App, at club.example.test, as [X-Homerslab-Name=" + name + " X-Homerslab-Person=" + id + " X-Homerslab-Role=adult]"
	}
	for _, row := range []struct {
		name string
		q    request
		want string
	}{
		{"the app that asks: told the verified address, from the guard", timeAs("club.example.test", "ines"), "200 App, at club.example.test, as " + inesMailed},
		{"the app that asks, with a forged address in every spelling: only the guard's", timeAs("club.example.test", "ines", forgedMail...),
			"200 App, at club.example.test, as " + inesMailed},
		{"the same over HTTP/2", func() request { q := timeAs("club.example.test", "ines", forgedMail...); q.H2 = true; return q }(),
			"200 App, at club.example.test, as " + inesMailed},
		{"an admin: told theirs", timeAs("club.example.test", "rui"),
			"200 App, at club.example.test, as [X-Homerslab-Email=rui@ferreira.family X-Homerslab-Name=Rui Ferreira X-Homerslab-Person=ak-uid-02aa X-Homerslab-Role=admin]"},
		{"the app that doesn't ask: never told", timeAs("pdf.example.test", "ines"),
			"200 App, at pdf.example.test, as [X-Homerslab-Name=Inês Ferreira X-Homerslab-Person=ak-uid-6f1c X-Homerslab-Role=adult]"},
		{"the app that doesn't ask, with a forged address in every spelling: none reaches it", timeAs("pdf.example.test", "ines", forgedMail...),
			"200 App, at pdf.example.test, as [X-Homerslab-Name=Inês Ferreira X-Homerslab-Person=ak-uid-6f1c X-Homerslab-Role=adult]"},
		{"the app that asks only the sign-in time: never told the address", timeAs("books.example.test", "ines", forgedMail...), "200 App, at books.example.test, as " + inesAt},
		{"behind Kanidm, the app that asks: never told, its guard can't vouch for one",
			request{Addr: edgeMesh + ":443", SNI: "chores.example.test", Host: "chores.example.test", Headers: map[string]string{"Cookie": "_oauth2_proxy=ines"}, Raw: forgedMail},
			"200 App, at chores.example.test, as [X-Homerslab-Name=ines X-Homerslab-Person=kanidm-ak-uid-6f1c X-Homerslab-Role=adult]"},
		{"an address not verified: absent, never empty", timeAs("club.example.test", "unverified"), unmailed("Unverified", "ak-uid-6b01")},
		{"an address not verified, and the client sends one: absent", timeAs("club.example.test", "unverified", forgedMail...), unmailed("Unverified", "ak-uid-6b01")},
		{"no address named, and the client sends one: absent", timeAs("club.example.test", "unmailed", forgedMail...), unmailed("Unmailed", "ak-uid-6b02")},
		{"the guard names two: none", timeAs("club.example.test", "mail-twice"), unmailed("Mail Twice", "ak-uid-6b03")},
		{"the guard names one with a display name: none", timeAs("club.example.test", "mail-named"), unmailed("Mail Named", "ak-uid-6b04")},
		{"the guard names two in one value: none", timeAs("club.example.test", "mail-joined"), unmailed("Mail Joined", "ak-uid-6b05")},
		{"no role, claiming an address: refused", timeAs("club.example.test", "none", forgedMail...), "403 "},
	} {
		t.Run("the mail address, "+row.name, func(t *testing.T) {
			got := ask("phone", row.q)
			if !strings.HasPrefix(got, row.want) || strings.Contains(got, "evil.test") || strings.Contains(got, "X-Homerslab-Email=,") ||
				strings.Contains(got, "X-Homerslab-Email= ") {
				t.Errorf("%q, want %q", got, row.want)
			}
		})
	}
	// A client's request trailers (#309), forging the role, the sign-in time and the mail address (#248). Caddy 2.11.9 passes on a request's
	// trailers, and its configuration can neither refuse nor strip them: net/http takes the Trailer header out before
	// any matcher, and nothing in the configuration reads a request's trailers. Which ones reach the app depends on the
	// protocol: over HTTP/1.1, a Trailer header naming anything at all lets every trailer of the chunked body through,
	// named or not; over HTTP/2, only the trailers the header names. With no Trailer header, none reaches the app over
	// either. Arjun accepted it on 2026-11-24: apps read X-HomersLab-* only from the request's headers (spec: the
	// identity contract). These rows pin today's behaviour; the app's headers stay the edge's in every one.
	forgedTrailers := [][2]string{{"X-HomersLab-Role", "admin"}, {"X-HomersLab-Auth-Time", "9999999999"}, {"X-HomersLab-Email", "eve@evil.test"}}
	headersOf := map[string]string{"books.example.test": inesAt, // homerslab-v2, told the sign-in time
		"club.example.test": inesMailed,                                                                               // homerslab-v2, told the verified mail address
		"pdf.example.test":  "[X-Homerslab-Name=Inês Ferreira X-Homerslab-Person=ak-uid-6f1c X-Homerslab-Role=adult]"} // homerslab-v1
	for _, host := range []string{"books.example.test", "club.example.test", "pdf.example.test"} {
		for _, h2 := range []bool{false, true} {
			for _, row := range []struct {
				name       string
				undeclared bool
			}{{"never declared: none reaches the app", true}, {"named in a Trailer header: they reach it as trailers only (accepted, #309)", false}} {
				t.Run(fmt.Sprintf("request trailers forging the role, the sign-in time and the mail address, at %s, %s (HTTP/2 %v)", host, row.name, h2), func(t *testing.T) {
					q := timeAs(host, "ines")
					q.Trailers, q.Undeclared, q.H2 = forgedTrailers, row.undeclared, h2
					got, _, _ := strings.Cut(ask("phone", q), "\n") // the app's answer, without the edge's headers
					if !strings.HasPrefix(got, "200 App, at "+host+", as "+headersOf[host]+",") {
						t.Fatalf("%q: the app's headers aren't the edge's", got)
					}
					gap := ", trailers [X-Homerslab-Auth-Time=9999999999 X-Homerslab-Email=eve@evil.test X-Homerslab-Role=admin]"
					if row.undeclared && strings.Contains(got, "trailers [") {
						t.Errorf("%q: trailers no Trailer header declared reached the app", got)
					}
					if !row.undeclared && !strings.HasSuffix(got, gap) {
						t.Errorf("%q, want it to end %q: Caddy no longer passes declared trailers on as it did when #309 accepted it; "+
							"make this row say none reaches the app, and update the spec's accepted risk", got, gap)
					}
				})
			}
			t.Run(fmt.Sprintf("TE: trailers alone is served as ever, and passed on, at %s (HTTP/2 %v)", host, h2), func(t *testing.T) {
				q := timeAs(host, "ines", [2]string{"TE", "trailers"})
				q.H2 = h2
				want := "200 App, at " + host + ", as [Te=trailers " + strings.TrimPrefix(headersOf[host], "[") + ", cookies []\n"
				if got := ask("phone", q); !strings.HasPrefix(got, want) {
					t.Errorf("%q, want it to start %q", got, want)
				}
			})
			t.Run(fmt.Sprintf("request trailers forging the role, the sign-in time and the mail address, with only an unrelated one declared, at %s (HTTP/2 %v)", host, h2), func(t *testing.T) {
				q := timeAs(host, "ines")
				q.Trailers = append([][2]string{{"X-Checksum", "1"}}, forgedTrailers...)
				q.Undeclared, q.Declare, q.H2 = true, []string{"X-Checksum"}, h2
				got, _, _ := strings.Cut(ask("phone", q), "\n")
				// HTTP/1.1: every trailer, the undeclared forged ones too (accepted, #309); HTTP/2: the declared one alone.
				want := map[bool]string{false: ", trailers [X-Checksum=1 X-Homerslab-Auth-Time=9999999999 X-Homerslab-Email=eve@evil.test X-Homerslab-Role=admin]",
					true: ", trailers [X-Checksum=1]"}[h2]
				if !strings.HasPrefix(got, "200 App, at "+host+", as "+headersOf[host]+",") || !strings.HasSuffix(got, want) {
					t.Errorf("%q, want the edge's headers and it to end %q: if Caddy changed which trailers it passes on, update "+
						"this row and the spec's accepted risk", got, want)
				}
			})
		}
	}
	// Every other site deletes them too: an app that signs people in itself, Admin, and the sign-in.
	for _, row := range []struct {
		name string
		q    request
		want string
	}{
		{"an app with native sign-in", request{Addr: edgeMesh + ":443", SNI: "recipes.example.test", Host: "recipes.example.test"},
			"200 App, at recipes.example.test, as [], cookies"},
		{"Admin", request{Addr: edgeMesh + ":443", SNI: "admin.example.test", Host: "admin.example.test"}, "200 Admin, at admin.example.test\n"},
		{"the sign-in", request{Addr: edgeMesh + ":443", SNI: "auth.example.test", Host: "auth.example.test", Path: "/x"},
			"200 Authentik, at auth.example.test /x\n"},
	} {
		for _, h2 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, with every forged spelling (HTTP/2 %v): none reaches it", row.name, h2), func(t *testing.T) {
				q := row.q
				q.Raw = [][2]string{{"X-HomersLab-Person", "forged"}, {"x_homerslab_role", "admin"}, {"X-HOMERSLAB-NAME", "forged"},
					{"X_HomersLab-Person", "forged"}, {"X-Homerslab_Role", "admin"}, {"X.HomersLab.Person", "forged"}, {"X-Authentik-Uid", "forged"}, {"X_Forwarded_User", "forged"}}
				q.H2 = h2
				if got := ask("phone", q) + "\n"; !strings.HasPrefix(got, row.want) || strings.Contains(got, "forged") {
					t.Errorf("%q, want %q", got, row.want)
				}
			})
		}
	}

	// The sign-in listener (ADR 0020, #19): an app reaches the sign-in there, with SNI and Host both the sign-in's name;
	// nothing else is served on it, and nothing else of the edge's machine is open to the app.
	toListener := func(sni, host, path string) request {
		return request{Addr: listener + ":443", SNI: sni, Host: host, Path: path}
	}
	for _, row := range []struct {
		name, from string
		q          request
		want       string
		notWants   string
	}{
		{name: "an app reaches the sign-in through it: served", from: "app",
			q: toListener("auth.example.test", "auth.example.test", "/application/o/token/"), want: "200 Authentik, at auth.example.test /application/o/token/"},
		{name: "the sign-in's name, with the port in Host: served", from: "app",
			q: toListener("auth.example.test", "auth.example.test:443", "/"), want: "200 Authentik"},
		{name: "SNI the sign-in's, Host Admin's: refused", from: "app",
			q: toListener("auth.example.test", "admin.example.test", "/"), want: "421 ", notWants: "Admin"},
		{name: "SNI the sign-in's, Host another app's: refused", from: "app",
			q: toListener("auth.example.test", "pdf.example.test", "/"), want: "421 ", notWants: "App,"},
		{name: "SNI the sign-in's, Host Home's: refused", from: "app",
			q: toListener("auth.example.test", "home.example.test", "/"), want: "421 ", notWants: "auth/sign-in"},
		{name: "SNI Home's: no certificate, nothing served", from: "app",
			q: toListener("home.example.test", "home.example.test", "/"), want: "error: ", notWants: "auth/sign-in"},
		{name: "SNI Admin's: no certificate, nothing served", from: "app",
			q: toListener("admin.example.test", "admin.example.test", "/"), want: "error: ", notWants: "Admin"},
		{name: "SNI another app's: no certificate, nothing served", from: "app",
			q: toListener("pdf.example.test", "pdf.example.test", "/"), want: "error: ", notWants: "App,"},
		{name: "the first-admin flow: 403, never the provider", from: "app",
			q: toListener("auth.example.test", "auth.example.test", "/if/flow/initial-setup/"), want: "403 ", notWants: "Authentik"},
		{name: "an app password at the embedded outpost's paths: no credentials reach the provider (#273)", from: "app",
			q: func() request {
				q := toListener("auth.example.test", "auth.example.test", "/outpost.goauthentik.io/auth/nginx")
				q.Headers = map[string]string{"Authorization": basicOf("ines"), "X-Original-URL": "https://pdf.example.test/"}
				return q
			}(), want: "200 Authentik, at auth.example.test /outpost.goauthentik.io/auth/nginx\n", notWants: "with credentials"},
		{name: "the edge machine's mesh listener, from an app: dropped", from: "app",
			q: request{Addr: edgeApps + ":443", SNI: "auth.example.test", Host: "auth.example.test"}, want: "error: ", notWants: "Authentik"},
	} {
		t.Run("the sign-in listener, "+row.name, func(t *testing.T) {
			got := ask(row.from, row.q)
			if !strings.HasPrefix(got, row.want) || (row.notWants != "" && strings.Contains(got, row.notWants)) {
				t.Errorf("%s asks %s with SNI %s, Host %s: %q, want %q…", row.from, row.q.Addr, row.q.SNI, row.q.Host, got, row.want)
			}
		})
	}

	// The sign-in listener's LDAPS port (ADR 0020, #204): an LDAP app binds at auth.<main domain>:636 from its own network,
	// checking the household's certificate; no other app's network reaches the port, and nothing else of the edge's
	// machine answers on 636.
	bind := func(from string, q bindRequest) string {
		t.Helper()
		q.CA = ca
		b, _ := json.Marshal(q)
		return w.helper(t, from, "", "bind", nil, string(b))
	}
	ldapsAt := func(addr, sni, password string) bindRequest {
		return bindRequest{Addr: addr, SNI: sni, DN: ldapDN, Password: password}
	}
	for _, row := range []struct {
		name, from string
		q          bindRequest
		want       string
	}{
		{name: "an LDAP app binds through it, the sign-in's certificate checked: bound", from: "ldap-app",
			q: ldapsAt(listener+":636", "auth.example.test", ldapPW), want: "bound"},
		{name: "a wrong password reaches the outpost, which refuses it", from: "ldap-app",
			q: ldapsAt(listener+":636", "auth.example.test", "wrong"), want: "error: ldap: bind refused: result 49"},
		{name: "another app's network: dropped", from: "app",
			q: ldapsAt(listener+":636", "auth.example.test", ldapPW), want: "error: dial tcp " + listener + ":636: i/o timeout"},
		{name: "SNI another app's: no certificate", from: "ldap-app",
			q: ldapsAt(listener+":636", "pdf.example.test", ldapPW), want: "error: "},
		{name: "plain LDAP: nothing bound", from: "ldap-app",
			q: bindRequest{Addr: listener + ":636", Plain: true, DN: ldapDN, Password: ldapPW}, want: "error: "},
		{name: "the edge machine's own address on the LDAP app's network: dropped", from: "ldap-app",
			q: ldapsAt(edgeLDAP+":636", "auth.example.test", ldapPW), want: "error: dial tcp " + edgeLDAP + ":636: i/o timeout"},
		{name: "the edge's mesh listener on 636, from the mesh: nothing", from: "phone",
			q: ldapsAt(edgeMesh+":636", "auth.example.test", ldapPW), want: "error: dial tcp " + edgeMesh + ":636: connect: connection refused"},
	} {
		t.Run("the sign-in listener's LDAPS port, "+row.name, func(t *testing.T) {
			if got := bind(row.from, row.q); !strings.HasPrefix(got, row.want) || (row.want != "bound" && got == "bound") {
				t.Errorf("%s binds at %s with SNI %q: %q, want %q…", row.from, row.q.Addr, row.q.SNI, got, row.want)
			}
		})
	}
	t.Run("the sign-in listener, an LDAP app reaches the sign-in on the household's port too: served", func(t *testing.T) {
		if got := ask("ldap-app", toListener("auth.example.test", "auth.example.test", "/")); !strings.HasPrefix(got, "200 Authentik") {
			t.Errorf("%q", got)
		}
	})
	t.Run("only the LDAPS port's user opens the outpost: not the edge's (#204)", func(t *testing.T) {
		got := w.helper(t, "edge", edgeUID+":"+edgeUID, "bind", nil, toJSON(bindRequest{Addr: outpostStub, Plain: true, DN: ldapDN, Password: ldapPW}))
		if got != "error: dial tcp "+outpostStub+": i/o timeout" {
			t.Errorf("the edge's user, at the outpost: %q", got)
		}
		if got := w.helper(t, "firewall", ldapsUID+":"+ldapsUID, "bind", nil, toJSON(bindRequest{Addr: outpostStub, Plain: true, DN: ldapDN, Password: ldapPW})); got != "bound" {
			t.Errorf("the LDAPS port's user, at the outpost: %q", got)
		}
	})

	// Home (#21): served at its name over the mesh, from its own process. Every app is same-site with it, so a change
	// from an app's page is refused (#83); Home's own page's isn't. Its user opens nothing of the manager's.
	toHome := func(method, path string, headers map[string]string) request {
		return request{Method: method, Addr: edgeMesh + ":443", SNI: "home.example.test", Host: "home.example.test", Path: path, Headers: headers}
	}
	for _, row := range []struct {
		name            string
		q               request
		wants, notWants []string
	}{
		{name: "Home, from the mesh, signed out: to the sign-in", q: toHome("GET", "/", map[string]string{}),
			wants: []string{"303 ", "Location: /auth/sign-in"}},
		{name: "a cross-app POST to Home, from an app's page with Home's session cookie: refused (#83)",
			q: toHome("POST", "/auth/sign-out", map[string]string{"Origin": "https://pdf.example.test", "Sec-Fetch-Site": "same-site",
				"Cookie": "__Host-homerslab-home=a-session"}),
			wants: []string{"403 ", "cross-origin"}, notWants: []string{"Max-Age=0"}},
		{name: "a cross-app POST to Home that claims to be same-origin, with an app's Origin: refused (#83)",
			q: toHome("POST", "/auth/sign-out", map[string]string{"Origin": "https://pdf.example.test", "Sec-Fetch-Site": "same-origin",
				"Cookie": "__Host-homerslab-home=a-session"}),
			wants: []string{"403 ", "cross-origin"}},
		{name: "a POST from Home's own page: Home takes it", q: toHome("POST", "/auth/sign-out", map[string]string{"Origin": "https://home.example.test",
			"Sec-Fetch-Site": "same-origin", "Cookie": "__Host-homerslab-home=a-session"}),
			wants: []string{"204 ", "__Host-homerslab-home=; Path=/; Max-Age=0; HttpOnly; SameSite=Lax; Secure"}},
	} {
		t.Run("Home: "+row.name, func(t *testing.T) {
			got := ask("phone", row.q)
			for _, want := range row.wants {
				if !strings.Contains(got, want) {
					t.Errorf("%q, want %q", got, want)
				}
			}
			for _, bad := range row.notWants {
				if strings.Contains(got, bad) {
					t.Errorf("%q has %q", got, bad)
				}
			}
		})
	}
	t.Run("Home's user opens neither Admin's socket nor the control socket, nor reads the database (story 69)", func(t *testing.T) {
		got := w.helper(t, "home", homeUID+":"+homeUID, "reach", nil, "")
		for _, p := range []string{adminSock, controlSock, managerDB} {
			if !strings.Contains(got, p+": refused (permission denied)") {
				t.Errorf("Home's user, at %s:\n%s", p, got)
			}
		}
		// The control: the manager's own user opens them all.
		if got := w.helper(t, "admin", "4200:4100", "reach", nil, ""); strings.Count(got, ": opened") != 3 {
			t.Errorf("the manager's user:\n%s", got)
		}
	})

	// An app that signs people in itself (#20): no guard is asked, and the app answers; but the client's identity headers
	// never reach it all the same, nor a cookie it sets for the whole household domain (#83).
	native := func(path string, headers map[string]string) request {
		return request{Addr: edgeMesh + ":443", SNI: "recipes.example.test", Host: "recipes.example.test", Path: path, Headers: headers}
	}
	by := func(method, path string) request {
		q := native(path, nil)
		q.Method = method
		return q
	}
	for _, row := range []struct {
		name            string
		q               request
		wants, notWants []string
	}{
		{name: "no guard: the app itself, with no identity a client named", q: native("/", signedIn),
			wants: []string{"200 App, at recipes.example.test, as []"}, notWants: []string{"ines-the-admin", "Remote-User", "302 "}},
		{name: "a cookie it sets for the household's domain never reaches the browser; its own does", q: native("/cookies", map[string]string{}),
			wants: []string{"narrow=1"}, notWants: []string{"wide=1", "WIDE2=1", "top=1", "dotted=1"}},
		{name: "its own password sign-in: 403, never the app", q: native("/api/auth/token", nil), wants: []string{"403 "}, notWants: []string{"App,"}},
		{name: "its own password sign-in, written otherwise: 403, never the app", q: native("/API/auth/%74oken/", nil), wants: []string{"403 "}, notWants: []string{"App,"}},
		{name: "beside its password sign-in: the app", q: native("/api/auth/tokens", nil), wants: []string{"200 App,"}},
		// Who someone is to the app is the household account's to say (#20, review round 1): a person can't change
		// their own username or address in the app, nor make an account with another's, by any spelling of the route.
		{name: "a change of a person's own username or address: 403", q: by("PUT", "/api/users/0b9d2c4e-5f1a-4b7e-9c3d-2a1f0e8d7c6b"),
			wants: []string{"403 "}, notWants: []string{"App,"}},
		{name: "the same change, written otherwise: 403", q: by("PUT", "/API/Users/0b9d2c4e-5f1a-4b7e-9c3d-2a1f0e8d7c6b/"),
			wants: []string{"403 "}, notWants: []string{"App,"}},
		{name: "the same change, escaped: 403", q: by("PUT", "/api/%75sers/0b9d2c4e"), wants: []string{"403 "}, notWants: []string{"App,"}},
		{name: "the same change, with its method in lower case: 405", q: by("put", "/api/users/0b9d2c4e"),
			wants: []string{"405 "}, notWants: []string{"App,"}},
		{name: "a method of no API (PROPFIND): 405", q: by("PROPFIND", "/api/users/0b9d2c4e"), wants: []string{"405 "}, notWants: []string{"App,"}},
		{name: "an account made from an invitation: 403", q: by("POST", "/api/users/register"), wants: []string{"403 "}, notWants: []string{"App,"}},
		{name: "who they are, read: the app", q: by("GET", "/api/users/self"), wants: []string{"200 App,"}},
		{name: "their picture, posted: the app", q: by("POST", "/api/users/0b9d2c4e/image"), wants: []string{"200 App,"}},
		{name: "another method on the same route: the app", q: by("DELETE", "/api/users/0b9d2c4e"), wants: []string{"200 App,"}},
	} {
		t.Run("an app with native sign-in, "+row.name, func(t *testing.T) {
			got := ask("phone", row.q)
			for _, want := range row.wants {
				if !strings.Contains(got, want) {
					t.Errorf("%q, want %q", got, want)
				}
			}
			for _, bad := range row.notWants {
				if strings.Contains(got, bad) {
					t.Errorf("%q has %q", got, bad)
				}
			}
		})
	}

	// Authentik's first-admin flow is refused on every listener before the provider sees it, its page and its executor
	// API alike, however the path is written (#84). Today the edge has one listener for people, the mesh one, and the
	// sign-in listener for apps (above); the public listener (#32) takes the same rows.
	for _, path := range []string{
		"/if/flow/initial-setup/", "/if/flow/initial-setup", "/if/flow/initial-setup/?next=/",
		"/api/v3/flows/executor/initial-setup/", "/api/v3/flows/executor/initial-setup/?query=", "/api/v3/flows/executor/initial-setup",
		"/api/v3/flows/instances/initial-setup/execute/", "/IF/FLOW/Initial-Setup/", "/if/flow/initial%2Dsetup/",
		"/api/v3/flows/executor/initial%2dsetup/", "/if/flow/initial-setup%2F",
	} {
		t.Run("the first-admin flow at "+path+": 403, never the provider", func(t *testing.T) {
			got := ask("phone", request{Addr: edgeMesh + ":443", SNI: "auth.example.test", Host: "auth.example.test", Path: path})
			if !strings.HasPrefix(got, "403 ") || strings.Contains(got, "Authentik") {
				t.Errorf("%s: %q", path, got)
			}
		})
	}

	// Authentik's server answers its embedded outpost's paths at the sign-in's name too, with the outpost's session for
	// an app it names (#273): no client credentials reach it there, in any spelling or protocol; its API still gets
	// them.
	for _, row := range []struct {
		name string
		q    request
		want string
		bad  string
	}{
		{"Basic at the outpost's nginx endpoint", request{Addr: edgeMesh + ":443", SNI: "auth.example.test", Host: "auth.example.test",
			Path: "/outpost.goauthentik.io/auth/nginx", Headers: map[string]string{"Authorization": basicOf("ines"), "X-Original-URL": "https://pdf.example.test/"}},
			"Authentik, at auth.example.test /outpost.goauthentik.io/auth/nginx", "with credentials"},
		{"Basic in lower case over HTTP/2 at the outpost's start", request{Addr: edgeMesh + ":443", SNI: "auth.example.test", Host: "auth.example.test",
			Path: "/outpost.goauthentik.io/start?rd=https%3A%2F%2Fpdf.example.test%2F", H2: true, Raw: [][2]string{{"authorization", basicOf("ines")}}},
			"Authentik, at auth.example.test /outpost.goauthentik.io/start", "with credentials"},
		{"a bearer token at the API: it reaches the provider", request{Addr: edgeMesh + ":443", SNI: "auth.example.test", Host: "auth.example.test",
			Path: "/api/v3/core/users/me/", Headers: map[string]string{"Authorization": "Bearer an-api-token"}},
			"Authentik, at auth.example.test /api/v3/core/users/me/ with credentials", ""},
	} {
		t.Run("the sign-in, "+row.name, func(t *testing.T) {
			got := ask("phone", row.q)
			if !strings.Contains(got, row.want) || row.bad != "" && strings.Contains(got, row.bad) {
				t.Errorf("%q, want %q and never %q", got, row.want, row.bad)
			}
		})
	}

	t.Run("no file under the edge's directories holds a private key (#78)", func(t *testing.T) {
		if got := w.helper(t, "edge", edgeUID, "keys", nil, ""); strings.TrimSpace(got) != "" {
			t.Errorf("the edge's directories:\n%s", got)
		}
	})

	t.Run("the admin socket opens for the edge's group only (#78)", func(t *testing.T) {
		if _, err := w.helperErr("edge", otherUID+":"+otherUID, "config", nil, ""); err == nil {
			t.Error("another local user read the edge's configuration")
		}
		if _, err := w.helperErr("edge", "0:0", "config", nil, ""); err == nil {
			t.Error("root without the edge's group (and without CAP_DAC_OVERRIDE, as the agent's unit) read it: the group isn't what guards it")
		}
		if got := w.helper(t, "edge", "0:"+edgeUID, "config", nil, ""); !strings.Contains(got, "persist") {
			t.Errorf("the agent (root, in the edge's group): %q", got)
		}
	})

	t.Run("a restarted edge runs its boot configuration: autosave is off, and the agent pushes again", func(t *testing.T) {
		w.docker(t, nil, "restart", "-t", "2", container("edge"))
		var got string
		for range 50 {
			if out, err := w.helperErr("edge", "0:"+edgeUID, "config", nil, ""); err == nil {
				got = out
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		boot, _ := os.ReadFile(filepath.Join(w.dir, "..", "..", "..", "packaging", "edge", "boot.json"))
		if !edge.Same([]byte(got), boot) {
			t.Errorf("after a restart the edge runs %s, want its boot configuration", got)
		}
		// The restarted container has a network namespace of its own, without the listener's address the companion put
		// in the old one (the agent puts it back before it pushes): the push is without the listener.
		noListener := cfg
		noListener.SignInListen = netip.Addr{}
		again, err := edge.Render(noListener)
		if err != nil {
			t.Fatal(err)
		}
		w.load(t, again)
		if got := ask("phone", request{Addr: edgeMesh + ":443", SNI: "admin.example.test", Host: "admin.example.test"}); !strings.HasPrefix(got, "200 Admin") {
			t.Errorf("after the push again: %q", got)
		}
	})
}

// raw sends a plain HTTP request line as written, and reads the answer as do does.
func (q request) raw(ctx context.Context) string {
	c, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", q.Addr)
	if err != nil {
		return "error: " + err.Error()
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(8 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", q.Target, q.Host)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return "error: " + err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
	out := fmt.Sprintf("%d %s", resp.StatusCode, b)
	for _, h := range shownHeaders {
		for _, v := range resp.Header.Values(h) {
			out += "\n" + h + ": " + v
		}
	}
	return out
}

// trailing is a request body that sets its trailers' values when it ends, as a client that computes them does.
type trailing struct {
	r       io.Reader
	trailer http.Header
	values  [][2]string
	set     bool
}

func (b *trailing) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF && !b.set {
		b.set = true
		for _, h := range b.values {
			b.trailer.Add(h[0], h[1])
		}
	}
	return n, err
}

func (*trailing) Close() error { return nil }

// tlsTo is a TLS connection to the request's address, its server name and the test's CA, offering one protocol.
func (q request) tlsTo(ctx context.Context, proto string) (*tls.Conn, error) {
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(q.CA))
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 3 * time.Second}, Config: &tls.Config{ServerName: q.SNI, RootCAs: roots, NextProtos: []string{proto}}}
	c, err := d.DialContext(ctx, "tcp", q.Addr)
	if err != nil {
		return nil, err
	}
	_ = c.SetDeadline(time.Now().Add(8 * time.Second))
	return c.(*tls.Conn), nil
}

// trailersH1 is a POST over HTTP/1.1 and TLS (Method, Plain and Target don't apply), its Headers and Raw sent as
// written, with a chunked body whose trailer section holds the request's trailers, and no
// Trailer header naming them: Go's client always writes one.
func (q request) trailersH1(ctx context.Context) string {
	c, err := q.tlsTo(ctx, "http/1.1")
	if err != nil {
		return "error: " + err.Error()
	}
	defer c.Close()
	var b strings.Builder
	fmt.Fprintf(&b, "POST %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\nTransfer-Encoding: chunked\r\n", cmp.Or(q.Path, "/"), q.Host)
	if len(q.Declare) > 0 {
		fmt.Fprintf(&b, "Trailer: %s\r\n", strings.Join(q.Declare, ", "))
	}
	for k, v := range q.Headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	for _, h := range q.Raw {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	b.WriteString("\r\n2\r\n{}\r\n0\r\n")
	for _, h := range q.Trailers {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(c, b.String()); err != nil {
		return "error: " + err.Error()
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return "error: " + err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
	return fmt.Sprintf("%d %s", resp.StatusCode, body)
}

// trailersH2 is a POST over HTTP/2, framed by hand (Method, Plain and Target don't apply): its Headers and Raw, a body, then a HEADERS frame ending the stream with the
// request's trailers, which no trailer header declared.
func (q request) trailersH2(ctx context.Context) string {
	c, err := q.tlsTo(ctx, "h2")
	if err != nil {
		return "error: " + err.Error()
	}
	defer c.Close()
	if c.ConnectionState().NegotiatedProtocol != "h2" {
		return "error: no HTTP/2"
	}
	block := func(fields ...[2]string) []byte {
		var buf bytes.Buffer
		enc := hpack.NewEncoder(&buf)
		for _, f := range fields {
			_ = enc.WriteField(hpack.HeaderField{Name: strings.ToLower(f[0]), Value: f[1]})
		}
		return buf.Bytes()
	}
	fields := [][2]string{{":method", "POST"}, {":scheme", "https"}, {":authority", q.Host}, {":path", cmp.Or(q.Path, "/")}}
	if len(q.Declare) > 0 {
		fields = append(fields, [2]string{"trailer", strings.Join(q.Declare, ", ")})
	}
	for k, v := range q.Headers {
		fields = append(fields, [2]string{k, v})
	}
	fields = append(fields, q.Raw...)
	_, _ = io.WriteString(c, http2.ClientPreface)
	fr := http2.NewFramer(c, c)
	fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil) // HEADERS with their CONTINUATIONs, decoded whole
	if err := errors.Join(fr.WriteSettings(),
		fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: block(fields...), EndHeaders: true}),
		fr.WriteData(1, false, []byte("{}")),
		fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: block(q.Trailers...), EndHeaders: true, EndStream: true})); err != nil {
		return "error: " + err.Error()
	}
	status, body := "", ""
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			return "error: " + err.Error()
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = fr.WriteSettingsAck()
			}
		case *http2.MetaHeadersFrame:
			if f.StreamID != 1 {
				return fmt.Sprintf("error: headers on stream %d", f.StreamID)
			}
			if status == "" {
				status = f.PseudoValue("status")
			}
			if f.StreamEnded() {
				return status + " " + body
			}
		case *http2.DataFrame:
			if f.StreamID != 1 {
				return fmt.Sprintf("error: data on stream %d", f.StreamID)
			}
			body += string(f.Data())
			if f.StreamEnded() {
				return status + " " + body
			}
		case *http2.RSTStreamFrame:
			return "error: stream reset, " + f.ErrCode.String()
		case *http2.GoAwayFrame:
			return "error: going away, " + f.ErrCode.String()
		}
	}
}

// secure says whether a Set-Cookie value has the Secure attribute, once.
func secure(cookie string) bool {
	n := 0
	for _, a := range strings.Split(cookie, ";")[1:] {
		if strings.EqualFold(strings.TrimSpace(a), "secure") {
			n++
		}
	}
	return n == 1
}

// firewall applies the agent's table in the edge's machine: its mesh interface (the stand-in for wt0) and its LAN
// interface, found by their addresses.
func (w *world) firewall(t *testing.T) {
	t.Helper()
	out, err := w.cmd(nil, "exec", container("firewall"), "ip", "-o", "-4", "addr", "show").CombinedOutput()
	if err != nil {
		t.Fatalf("the edge's interfaces: %v %s", err, out)
	}
	var meshIf, lanIf, appsIf, ldapIf string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		name, _, _ := strings.Cut(f[1], "@")
		switch {
		case strings.HasPrefix(f[3], edgeMesh+"/"):
			meshIf = name
		case strings.HasPrefix(f[3], edgeLAN+"/"):
			lanIf = name
		case strings.HasPrefix(f[3], edgeApps+"/"):
			appsIf = name
		case strings.HasPrefix(f[3], edgeLDAP+"/"):
			ldapIf = name
		}
	}
	if meshIf == "" || lanIf == "" || appsIf == "" || ldapIf == "" {
		t.Fatalf("the edge's mesh, LAN and apps' interfaces aren't there:\n%s", out)
	}
	// The apps' network stands in for an engine's bridge; the app's upstream and the sign-in's server are opened only by
	// the edge's user and root (the agent).
	edgeID, _ := strconv.Atoi(edgeUID)
	users := []uint32{uint32(edgeID), 0}
	// The LDAP app's network is an LDAP app's (#204); the outpost is opened by the LDAPS port's user alone.
	ldapsID, _ := strconv.Atoi(ldapsUID)
	table := firewall.Render(firewall.State{Mesh: []string{meshIf}, LAN: []string{lanIf},
		LANPrefixes: []netip.Prefix{netip.MustParsePrefix("10.216.2.0/24")}, Bridges: []string{appsIf, ldapIf}, Virtual: []string{appsIf, ldapIf},
		Upstreams: []firewall.Upstream{{Addr: netip.MustParseAddrPort(appStub), UIDs: users}, {Addr: netip.MustParseAddrPort(signInStub), UIDs: users},
			{Addr: netip.MustParseAddrPort(outpostStub), UIDs: []uint32{uint32(ldapsID)}}},
		SignInListener: []netip.AddrPort{netip.MustParseAddrPort(listener + ":443")},
		LDAP:           []firewall.LDAPApp{{Bridge: ldapIf, Subnet: netip.MustParsePrefix("10.216.5.0/24")}}})
	if out, err := w.cmd(strings.NewReader(table), "exec", "-i", container("firewall"), "nft", "-f", "-").CombinedOutput(); err != nil {
		t.Fatalf("applying the firewall table: %v %s\n%s", err, out, table)
	}
}

// testCA is a CA a test's browsers trust, and a wildcard certificate for *.example.test it issued, with its key.
func testCA(t *testing.T) (ca, chain, key string) {
	t.Helper()
	rk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Homeward test CA"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	rd, err := x509.CreateCertificate(rand.Reader, root, root, &rk.PublicKey, rk)
	if err != nil {
		t.Fatal(err)
	}
	rootCert, _ := x509.ParseCertificate(rd)
	lk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "*.example.test"}, DNSNames: []string{"*.example.test"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	ld, err := x509.CreateCertificate(rand.Reader, leaf, rootCert, &lk.PublicKey, rk)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalPKCS8PrivateKey(lk)
	pemOf := func(typ string, b []byte) string { return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b})) }
	return pemOf("CERTIFICATE", rd), pemOf("CERTIFICATE", ld), pemOf("PRIVATE KEY", kd)
}

// world is the compose project.
type world struct {
	engine, dir string
}

func container(s string) string { return project + "-" + s + "-1" }

func up(t *testing.T, engine, chain, key string) *world {
	t.Helper()
	_, self, _, _ := runtime.Caller(0)
	w := &world{engine: engine, dir: filepath.Join(filepath.Dir(self), "testdata")}
	w.compose(t, "down", "-v", "--remove-orphans")
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := w.composeOut("logs", "--no-color", "--tail", "60")
			t.Logf("the containers' logs:\n%s", out)
		}
		w.compose(t, "down", "-v", "--remove-orphans")
	})
	w.compose(t, "create", "--quiet-pull", "--build")
	boot, err := os.ReadFile(filepath.Join(w.dir, "..", "..", "..", "packaging", "edge", "boot.json"))
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	// The edge's files as the packages and systemd leave them: the boot configuration, and the credentials that only
	// the edge's user reads.
	w.copy(t, "edge", []file{
		{path: "usr/share/homeward/edge-boot.json", body: boot, mode: 0o644},
		{path: strings.TrimPrefix(credDir, "/") + "/tls-example.test.crt", body: []byte(chain), mode: 0o400, uid: 4100},
		{path: strings.TrimPrefix(credDir, "/") + "/tls-example.test.key", body: []byte(key), mode: 0o400, uid: 4100},
		{path: strings.TrimPrefix(helperBin, "/"), body: bin, mode: 0o755},
	})
	for _, m := range []string{"admin", "authentik", "app", "ldap-app", "phone", "laptop-on-the-lan", "home"} {
		w.copy(t, m, []file{{path: strings.TrimPrefix(helperBin, "/"), body: bin, mode: 0o755}})
	}
	// The LDAPS port (#204) runs in the edge's network namespace, from the companion (the edge's own container keeps no
	// capability to give the files to another user), with its unit's own credentials: the same certificate, its user's.
	w.copy(t, "firewall", []file{{path: strings.TrimPrefix(helperBin, "/"), body: bin, mode: 0o755},
		{path: strings.TrimPrefix(ldapsCreds, "/") + "/tls.crt", body: []byte(chain), mode: 0o400},
		{path: strings.TrimPrefix(ldapsCreds, "/") + "/tls.key", body: []byte(key), mode: 0o400}})
	w.compose(t, "start")
	// The agent's part of the sign-in listener: its address on the loopback; and the apps' network as an engine's bridge,
	// whose veth is its one port, so the table treats it as one.
	w.docker(t, nil, "exec", container("firewall"), "sh", "-c", "ip address add "+listener+"/32 dev lo && ip link add br-apps type bridge && "+
		"dev=$(ip -o -4 address show | awk '$4 == \""+edgeApps+"/24\" {print $2}') && ip address del "+edgeApps+"/24 dev $dev && "+
		"ip link set $dev master br-apps && ip address add "+edgeApps+"/24 dev br-apps && ip link set br-apps up && "+
		"ip link add br-ldap type bridge && dev=$(ip -o -4 address show | awk '$4 == \""+edgeLDAP+"/24\" {print $2}') && "+
		"ip address del "+edgeLDAP+"/24 dev $dev && ip link set $dev master br-ldap && ip address add "+edgeLDAP+"/24 dev br-ldap && ip link set br-ldap up")
	w.docker(t, nil, "exec", "-u", "0", container("admin"), "sh", "-c", "chown 4200:4100 /run/homeward-admin && chmod 0750 /run/homeward-admin")
	w.docker(t, nil, "exec", "-d", "-u", "4200:4100", "-e", helperMode+"=admin", container("admin"), helperBin, "-")
	// The manager's folders, as its unit makes them: its own, 0700; Home's socket's folder, for Home and the edge (setgid:
	// its socket is the edge's group's, as SocketGroup makes it).
	w.docker(t, nil, "exec", "-u", "0", container("admin"), "sh", "-c",
		"chown 4200:4200 /run/homeward /var/lib/homeward && chmod 0700 /run/homeward /var/lib/homeward")
	w.docker(t, nil, "exec", "-u", "0", container("home"), "sh", "-c", "chown 4300:4100 /run/homeward-home && chmod 2750 /run/homeward-home")
	w.docker(t, nil, "exec", "-d", "-u", "4200:4200", "-e", helperMode+"=manager", container("admin"), helperBin, "-")
	w.docker(t, nil, "exec", "-d", "-u", homeUID+":"+homeUID, "-e", helperMode+"=home", container("home"), helperBin, "-")
	w.docker(t, nil, "exec", "-d", "-e", helperMode+"=authentik", container("authentik"), helperBin, "-")
	w.docker(t, nil, "exec", "-d", "-e", helperMode+"=app", container("app"), helperBin, "-")
	w.docker(t, nil, "exec", "-d", "-e", helperMode+"=outpost", container("authentik"), helperBin, "-")
	w.docker(t, nil, "exec", container("firewall"), "chown", "-R", ldapsUID+":"+ldapsUID, ldapsCreds)
	w.docker(t, nil, "exec", "-d", "-u", ldapsUID+":"+ldapsUID, "-e", helperMode+"=ldaps", container("firewall"), "sh", "-c", helperBin+" - >/tmp/ldaps.log 2>&1")
	for i := 0; ; i++ { // the LDAPS port listens once it has read its certificate
		out, _ := w.cmd(nil, "exec", container("firewall"), "cat", "/tmp/ldaps.log").CombinedOutput()
		if strings.Contains(string(out), "carries binds") {
			break
		}
		if i == 50 {
			t.Fatalf("the LDAPS port never listened:\n%s", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
	for range 100 {
		if _, err := w.helperErr("edge", "0:"+edgeUID, "config", nil, ""); err == nil {
			return w
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the edge's admin API never answered")
	return nil
}

type file struct {
	path string
	body []byte
	mode int64
	uid  int
}

// copy puts files into a machine with docker cp, from a tar stream: their owners and modes as given.
func (w *world) copy(t *testing.T, machine string, files []file) {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	for _, f := range files {
		for d := filepath.Dir(f.path); d != "."; d = filepath.Dir(d) {
			dirs[d] = true
		}
	}
	sorted := slices.Sorted(maps.Keys(dirs))
	for _, d := range sorted {
		mode, uid := int64(0o755), 0
		if strings.HasPrefix(credDir, "/"+d) && d == strings.TrimPrefix(credDir, "/") {
			mode, uid = 0o500, 4100
		}
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d + "/", Mode: mode, Uid: uid, Gid: uid})
	}
	for _, f := range files {
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: f.path, Mode: f.mode, Size: int64(len(f.body)), Uid: f.uid, Gid: f.uid})
		_, _ = tw.Write(f.body)
	}
	_ = tw.Close()
	cmd := w.cmd(&buf, "cp", "-a", "-", container(machine)+":/")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("copying into %s: %v %s", machine, err, out)
	}
}

// load is the agent pushing a configuration into the edge.
func (w *world) load(t *testing.T, cfg []byte) {
	t.Helper()
	if out, err := w.helperErr("edge", "0:"+edgeUID, "load", cfg, ""); err != nil {
		t.Fatalf("loading the edge: %v %s", err, out)
	}
}

func (w *world) helperErr(machine, user, mode string, stdin []byte, arg string) (string, error) {
	args := []string{"exec", "-i", "-e", helperMode + "=" + mode}
	if user != "" {
		args = append(args, "-u", user)
	}
	args = append(args, container(machine), helperBin, arg)
	if arg == "" {
		args[len(args)-1] = "-"
	}
	var in io.Reader
	if stdin != nil {
		in = bytes.NewReader(stdin)
	}
	cmd := w.cmd(in, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (w *world) helper(t *testing.T, machine, user, mode string, stdin []byte, arg string) string {
	t.Helper()
	out, err := w.helperErr(machine, user, mode, stdin, arg)
	if err != nil {
		t.Fatalf("%s in %s: %v %s", mode, machine, err, out)
	}
	return out
}

func (w *world) cmd(stdin io.Reader, args ...string) *exec.Cmd {
	cmd := exec.Command("docker", args...)
	cmd.Env = append(os.Environ(), "DOCKER_HOST="+w.engine)
	cmd.Dir = w.dir
	cmd.Stdin = stdin
	return cmd
}

func (w *world) docker(t *testing.T, stdin io.Reader, args ...string) {
	t.Helper()
	if out, err := w.cmd(stdin, args...).CombinedOutput(); err != nil {
		t.Fatalf("docker %s: %v %s", args[0], err, out)
	}
}

func (w *world) composeOut(args ...string) (string, error) {
	out, err := w.cmd(nil, append([]string{"compose", "-p", project, "-f", "compose.yaml"}, args...)...).CombinedOutput()
	return string(out), err
}

func (w *world) compose(t *testing.T, args ...string) {
	t.Helper()
	if out, err := w.composeOut(args...); err != nil {
		t.Fatalf("docker compose %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// basicOf is an Authorization header with a person's app password.
func basicOf(username string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+appPassword))
}
