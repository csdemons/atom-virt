package auth

import (
	"encoding/hex"
	"testing"
	"time"
)

func TestPBKDF2Vectors(t *testing.T) {
	// RFC 7914 / widely published PBKDF2-HMAC-SHA256 vectors.
	cases := []struct {
		iter int
		want string
	}{
		{1, "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"},
		{2, "ae4d0c95af6b46d32d0adff928f06dd02a303f8ef3c251dfd6e2d85a95474c43"},
		{4096, "c5e478d59288c841aa530db6845c4c8d962893a001ce4e11a4963873aa98134a"},
	}
	for _, c := range cases {
		got := hex.EncodeToString(pbkdf2([]byte("password"), []byte("salt"), c.iter, 32))
		if got != c.want {
			t.Fatalf("iterations %d: got %s, want %s", c.iter, got, c.want)
		}
	}
}

func TestHashAndVerify(t *testing.T) {
	salt, hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if len(salt) != saltLen*2 || len(hash) != keyLen*2 {
		t.Fatalf("unexpected lengths: salt %d, hash %d", len(salt), len(hash))
	}
	if !VerifyPassword("correct horse battery staple", salt, hash) {
		t.Fatal("the right password was rejected")
	}
	if VerifyPassword("wrong", salt, hash) {
		t.Fatal("the wrong password was accepted")
	}
	if VerifyPassword("correct horse battery staple", "zz", hash) {
		t.Fatal("a broken salt must not authenticate")
	}

	// Two hashes of the same password must differ: the salt is random.
	salt2, hash2, _ := HashPassword("correct horse battery staple")
	if salt == salt2 || hash == hash2 {
		t.Fatal("hashes are not salted")
	}
}

func TestRoleCapabilities(t *testing.T) {
	all := []Capability{CapVMs, CapTemplates, CapNetworks, CapDatastores, CapHostNet, CapUsers}

	for _, c := range all {
		if !RoleAdmin.Allows(c) {
			t.Errorf("admin must be allowed %s", c)
		}
		if RoleViewer.Allows(c) {
			t.Errorf("viewer must not be allowed %s", c)
		}
	}

	operator := map[Capability]bool{CapVMs: true, CapTemplates: true}
	for _, c := range all {
		if got := RoleOperator.Allows(c); got != operator[c] {
			t.Errorf("operator %s = %v, want %v", c, got, operator[c])
		}
	}
}

func TestSessions(t *testing.T) {
	store := NewSessions(time.Hour)

	sess, err := store.Create("dmitry", RoleAdmin)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if sess.Token == "" {
		t.Fatal("empty token")
	}
	got, ok := store.Get(sess.Token)
	if !ok || got.User != "dmitry" || got.Role != RoleAdmin {
		t.Fatalf("session lookup: %+v %v", got, ok)
	}
	if _, ok := store.Get("nope"); ok {
		t.Fatal("an unknown token must not resolve")
	}

	store.Delete(sess.Token)
	if _, ok := store.Get(sess.Token); ok {
		t.Fatal("a deleted session still resolves")
	}
}

func TestSessionsExpire(t *testing.T) {
	store := NewSessions(time.Minute)
	base := time.Now()
	store.now = func() time.Time { return base }

	sess, _ := store.Create("u", RoleViewer)
	store.now = func() time.Time { return base.Add(2 * time.Minute) }
	if _, ok := store.Get(sess.Token); ok {
		t.Fatal("an expired session still resolves")
	}
}

func TestDeleteUserSessions(t *testing.T) {
	store := NewSessions(time.Hour)
	a, _ := store.Create("alice", RoleOperator)
	b, _ := store.Create("bob", RoleOperator)

	store.DeleteUser("alice")
	if _, ok := store.Get(a.Token); ok {
		t.Fatal("alice's session survived")
	}
	if _, ok := store.Get(b.Token); !ok {
		t.Fatal("bob's session was removed by mistake")
	}
}

func TestTokenFromHeader(t *testing.T) {
	cases := map[string]string{
		"Bearer abc":  "abc",
		"bearer abc":  "abc",
		"Basic abc":   "",
		"":            "",
		"Bearer   x ": "x",
	}
	for in, want := range cases {
		if got := TokenFromHeader(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}
