package authentik

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ArjunRachithcf/homeward/internal/idp"
	"github.com/ArjunRachithcf/homeward/internal/testenv"
)

// A person's mail address is verified for the edge (#248) only while Homeward's mark names that same address: Authentik
// itself verifies no address (its own email scope says email_verified: false). Only MarkMailVerified marks it, and only
// the address the person has now. EnsurePerson never marks one, whatever the Person it is given says, keeps a mark
// while the address stays the same, and drops it when the address changes. The rest of their attributes is never
// touched; People reads the mark back. The guard's mapping reads it (the contract suite: a real Authentik).
func TestAMailAddressIsVerifiedOnlyWhileTheMarkNamesIt(t *testing.T) {
	testenv.Isolate(t)
	ctx := context.Background()
	f := withPeople()
	f.objs["/core/users/"][0]["email"] = "lena@ferreira.family"
	f.objs["/core/users/"][0]["attributes"] = map[string]any{"settings": map[string]any{"locale": "pt"}}
	a := f.open(t)
	mark := func() any {
		t.Helper()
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
		t.Errorf("nobody marked it: mark %v, verified %v", m, verified())
	}
	// A Person that says its address is verified (one read back and edited, say) marks nothing.
	lena.MailVerified = true
	if err := a.EnsurePerson(ctx, lena); err != nil {
		t.Fatal(err)
	}
	if m := mark(); m != nil || verified() {
		t.Errorf("EnsurePerson told the address is verified: mark %v, verified %v, want none", m, verified())
	}
	// Only the explicit writer marks it, and only the person's own address.
	if err := a.MarkMailVerified(ctx, "lena", "lena@elsewhere.example"); !errors.Is(err, idp.ErrMailChanged) || mark() != nil {
		t.Errorf("marking another address: %v, mark %v, want ErrMailChanged and none", err, mark())
	}
	if err := a.MarkMailVerified(ctx, "lena", ""); !errors.Is(err, idp.ErrMailChanged) || mark() != nil {
		t.Errorf("marking no address: %v, mark %v", err, mark())
	}
	if err := a.MarkMailVerified(ctx, "nobody", "lena@ferreira.family"); !errors.Is(err, idp.ErrNoPerson) {
		t.Errorf("marking someone who isn't there: %v, want ErrNoPerson", err)
	}
	if err := a.MarkMailVerified(ctx, "lena", "lena@ferreira.family"); err != nil {
		t.Fatal(err)
	}
	if m := mark(); m != "lena@ferreira.family" || !verified() {
		t.Errorf("verified: mark %v, verified %v, want the address", m, verified())
	}
	// Brought in line again with the same address (a rename): its verification stays.
	lena.MailVerified, lena.Name = false, "Lena F."
	if err := a.EnsurePerson(ctx, lena); err != nil {
		t.Fatal(err)
	}
	if m := mark(); m != "lena@ferreira.family" || !verified() {
		t.Errorf("the same address, renamed: mark %v, verified %v, want it kept", m, verified())
	}
	// Another address, even from a Person that says verified: nobody verified that one, and the mark goes.
	lena.Mail, lena.MailVerified = "lena@elsewhere.example", true
	if err := a.EnsurePerson(ctx, lena); err != nil {
		t.Fatal(err)
	}
	if m := mark(); m != nil || verified() {
		t.Errorf("a new address: mark %v, verified %v, want none", m, verified())
	}
	// A mark that names another address than the person's (the address changed in Authentik's console): not verified,
	// and EnsurePerson drops it, even when it brings back the address the mark names.
	f.objs["/core/users/"][0]["attributes"].(map[string]any)[MailVerifiedAttribute] = "lena@ferreira.family"
	if verified() {
		t.Error("a mark naming another address reads as verified")
	}
	if err := a.EnsurePerson(ctx, idp.Person{Username: "lena", Name: "Lena", Mail: "lena@ferreira.family", Role: idp.Adult}); err != nil {
		t.Fatal(err)
	}
	if m := mark(); m != nil || verified() {
		t.Errorf("a stale mark, the address changed back: mark %v, verified %v, want none", m, verified())
	}

	// A new person is made without a mark, whatever the Person says.
	maria := idp.Person{Username: "maria", Name: "Maria", Mail: "maria@ferreira.family", Role: idp.Adult, MailVerified: true}
	if err := a.EnsurePerson(ctx, maria); err != nil {
		t.Fatal(err)
	}
	if made := f.objs["/core/users/"][len(f.objs["/core/users/"])-1]; made["attributes"] != nil {
		t.Errorf("maria made with attributes %v, want none", made["attributes"])
	}
	// It never travels as JSON: a client can't say it.
	var p idp.Person
	if err := json.Unmarshal([]byte(`{"username":"x","mail":"x@ferreira.family","mailVerified":true,"MailVerified":true}`), &p); err != nil || p.MailVerified {
		t.Errorf("decoded %+v, %v: want MailVerified false", p, err)
	}
	if b, _ := json.Marshal(idp.Person{MailVerified: true}); strings.Contains(strings.ToLower(string(b)), "verified") {
		t.Errorf("encoded %s: want no MailVerified", b)
	}
	if !strings.HasPrefix(MailVerifiedAttribute, "homerslab") {
		t.Errorf("the mark %q isn't under Homeward's own name", MailVerifiedAttribute)
	}
}

// The mark is written on the attributes as they are just before the write (#248): another attribute set since the
// person was read is kept. A write that doesn't hold (another one came between) is checked and made once more.
func TestTheMailMarkIsWrittenOnTheAttributesAsTheyAreThen(t *testing.T) {
	testenv.Isolate(t)
	ctx := context.Background()
	f := withPeople()
	lena := f.objs["/core/users/"][0]
	lena["email"], lena["attributes"] = "lena@ferreira.family", map[string]any{}
	a := f.open(t)
	writes := 0
	f.after = func() {
		// After the first write, another one lands that drops the mark and sets an attribute of its own: the mark is
		// written once more, and that attribute kept.
		writes++
		if writes == 1 {
			lena["attributes"] = map[string]any{"theirs": "x"}
		}
	}
	if err := a.MarkMailVerified(ctx, "lena", "lena@ferreira.family"); err != nil {
		t.Fatal(err)
	}
	attrs := lena["attributes"].(map[string]any)
	if attrs[MailVerifiedAttribute] != "lena@ferreira.family" || attrs["theirs"] != "x" || writes != 2 {
		t.Errorf("attributes %v after %d writes, want the mark and theirs, after 2", attrs, writes)
	}
	// One that never holds: an error, never a loop.
	lena["attributes"] = map[string]any{}
	f.after = func() { lena["attributes"] = map[string]any{} }
	if err := a.MarkMailVerified(ctx, "lena", "lena@ferreira.family"); err == nil {
		t.Error("a mark that never held: no error")
	}
}
