package authentik

import (
	"context"
	"strings"
	"testing"

	"github.com/ArjunRachithcf/homeward/internal/idp"
	"github.com/ArjunRachithcf/homeward/internal/testenv"
)

// A person's mail address is verified for the edge (#248) only while Homeward's mark names that same address: Authentik
// itself verifies no address (its own email scope says email_verified: false). EnsurePerson marks it when told it is
// verified, keeps a mark that still names the person's address, and drops one that names another. The rest of their
// attributes is never touched; People reads the mark back. The guard's mapping reads it (the contract suite: a real
// Authentik).
func TestAMailAddressIsVerifiedOnlyWhileTheMarkNamesIt(t *testing.T) {
	testenv.Isolate(t)
	ctx := context.Background()
	f := withPeople()
	f.objs["/core/users/"][0]["email"] = "lena@ferreira.family"
	f.objs["/core/users/"][0]["attributes"] = map[string]any{"settings": map[string]any{"locale": "pt"}}
	a := f.open(t)
	mark := func() any {
		attrs, _ := f.objs["/core/users/"][0]["attributes"].(map[string]any)
		if attrs["settings"] == nil {
			t.Errorf("the person's other attributes went: %v", attrs)
		}
		return attrs[MailVerifiedAttribute]
	}
	verified := func() bool {
		t.Helper()
		ps, err := a.People(ctx, idp.Adult)
		if err != nil || len(ps) != 1 {
			t.Fatalf("people: %v %v", ps, err)
		}
		return ps[0].MailVerified
	}
	lena := idp.Person{Username: "lena", Name: "Lena", Mail: "lena@ferreira.family", Role: idp.Adult}

	if err := a.EnsurePerson(ctx, lena); err != nil {
		t.Fatal(err)
	}
	if m := mark(); m != nil || verified() {
		t.Errorf("nobody said it is verified: mark %v, verified %v", m, verified())
	}
	lena.MailVerified = true
	if err := a.EnsurePerson(ctx, lena); err != nil {
		t.Fatal(err)
	}
	if m := mark(); m != "lena@ferreira.family" || !verified() {
		t.Errorf("verified: mark %v, verified %v, want the address", m, verified())
	}
	// Brought in line again, without a word on it (a rename, say): the address is the same, so is its verification.
	lena.MailVerified, lena.Name = false, "Lena F."
	if err := a.EnsurePerson(ctx, lena); err != nil {
		t.Fatal(err)
	}
	if m := mark(); m != "lena@ferreira.family" || !verified() {
		t.Errorf("the same address, renamed: mark %v, verified %v, want it kept", m, verified())
	}
	// Another address: nobody verified that one.
	lena.Mail = "lena@elsewhere.example"
	if err := a.EnsurePerson(ctx, lena); err != nil {
		t.Fatal(err)
	}
	if m := mark(); m != nil || verified() {
		t.Errorf("a new address: mark %v, verified %v, want none", m, verified())
	}
	// A mark that names another address than the person's (the address changed in Authentik's console): not verified.
	f.objs["/core/users/"][0]["attributes"].(map[string]any)[MailVerifiedAttribute] = "lena@ferreira.family"
	if verified() {
		t.Error("a mark naming another address reads as verified")
	}
	// Told it is verified with no address: nothing to mark.
	if err := a.EnsurePerson(ctx, idp.Person{Username: "lena", Name: "Lena", Role: idp.Adult, MailVerified: true}); err != nil {
		t.Fatal(err)
	}
	if m := mark(); m != nil {
		t.Errorf("no address, verified: mark %v, want none", m)
	}

	// A new person told verified is made with the mark; one not told, without.
	for _, p := range []idp.Person{{Username: "maria", Name: "Maria", Mail: "maria@ferreira.family", Role: idp.Adult, MailVerified: true},
		{Username: "kiko", Name: "Kiko", Mail: "kiko@ferreira.family", Role: idp.Kid}} {
		if err := a.EnsurePerson(ctx, p); err != nil {
			t.Fatal(err)
		}
		made := f.objs["/core/users/"][len(f.objs["/core/users/"])-1]
		attrs, _ := made["attributes"].(map[string]any)
		if got := attrs[MailVerifiedAttribute]; (got == p.Mail) != p.MailVerified || !p.MailVerified && got != nil {
			t.Errorf("%s made with the mark %v, verified %v", p.Username, got, p.MailVerified)
		}
	}
	if !strings.HasPrefix(MailVerifiedAttribute, "homerslab") {
		t.Errorf("the mark %q isn't under Homeward's own name", MailVerifiedAttribute)
	}
}
