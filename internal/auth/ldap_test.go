package auth

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

// fakeLDAP answers the two commands the client issues. It reads the -y file to
// learn the password, which is exactly what the real ldapwhoami does.
type fakeLDAP struct {
	searchOut string
	searchErr error
	password  string // the password the directory expects
	log       []string
}

func (f *fakeLDAP) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.log = append(f.log, name+" "+strings.Join(args, " "))

	switch name {
	case "ldapsearch":
		if f.searchErr != nil {
			return nil, f.searchErr
		}
		return []byte(f.searchOut), nil
	case "ldapwhoami":
		var file string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-y" {
				file = args[i+1]
			}
		}
		if file == "" {
			return nil, errors.New("no secret file")
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(raw)) != f.password {
			return nil, errors.New("invalid credentials")
		}
		return []byte("u:dn"), nil
	}
	return nil, errors.New("unexpected command")
}

const searchResult = `dn: CN=Ivan Petrov,OU=People,DC=example,DC=ru
memberOf: CN=atom-virt-admins,OU=Groups,DC=example,DC=ru
memberOf: CN=Domain Users,CN=Users,DC=example,DC=ru
`

func newLDAPForTest(pass string) (*LDAP, *fakeLDAP) {
	runner := &fakeLDAP{searchOut: searchResult, password: pass}
	cfg := LDAPConfig{
		URL:           "ldaps://dc1.example.ru",
		BaseDN:        "dc=example,dc=ru",
		BindDN:        "cn=svc,ou=Service,dc=example,dc=ru",
		BindPassword:  "service-secret",
		AdminGroup:    "CN=atom-virt-admins,OU=Groups,DC=example,DC=ru",
		OperatorGroup: "CN=atom-virt-operators,OU=Groups,DC=example,DC=ru",
		DefaultRole:   RoleViewer,
	}
	return NewLDAP(cfg, runner), runner
}

func TestLDAPAuthenticate(t *testing.T) {
	client, runner := newLDAPForTest("user-secret")

	role, err := client.Authenticate(context.Background(), "i.petrov", "user-secret")
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if role != RoleAdmin {
		t.Fatalf("role = %s, want admin (the user is in the admin group)", role)
	}
	if len(runner.log) != 2 {
		t.Fatalf("expected a search and a bind, got %v", runner.log)
	}
	if !strings.HasPrefix(runner.log[0], "ldapsearch") || !strings.HasPrefix(runner.log[1], "ldapwhoami") {
		t.Fatalf("unexpected command order: %v", runner.log)
	}
}

func TestLDAPWrongPassword(t *testing.T) {
	client, _ := newLDAPForTest("user-secret")

	if _, err := client.Authenticate(context.Background(), "i.petrov", "wrong"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password: want ErrInvalidCredentials, got %v", err)
	}
}

func TestLDAPUnknownUser(t *testing.T) {
	client, runner := newLDAPForTest("user-secret")
	runner.searchOut = ""

	if _, err := client.Authenticate(context.Background(), "ghost", "user-secret"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("unknown user: want ErrInvalidCredentials, got %v", err)
	}
	// No second call: without a DN there is nothing to bind as.
	if len(runner.log) != 1 {
		t.Fatalf("unexpected commands: %v", runner.log)
	}
}

func TestLDAPRoleMapping(t *testing.T) {
	cases := []struct {
		name   string
		out    string
		expect Role
	}{
		{
			"operator group",
			"dn: CN=O,OU=People,DC=example,DC=ru\nmemberOf: CN=atom-virt-operators,OU=Groups,DC=example,DC=ru\n",
			RoleOperator,
		},
		{
			"no group",
			"dn: CN=N,OU=People,DC=example,DC=ru\nmemberOf: CN=Domain Users,CN=Users,DC=example,DC=ru\n",
			RoleViewer,
		},
		{
			"admin wins over operator",
			"dn: CN=A,OU=People,DC=example,DC=ru\nmemberOf: CN=atom-virt-operators,OU=Groups,DC=example,DC=ru\nmemberOf: CN=atom-virt-admins,OU=Groups,DC=example,DC=ru\n",
			RoleAdmin,
		},
	}
	for _, c := range cases {
		client, runner := newLDAPForTest("pw")
		runner.searchOut = c.out
		role, err := client.Authenticate(context.Background(), "u", "pw")
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if role != c.expect {
			t.Fatalf("%s: role = %s, want %s", c.name, role, c.expect)
		}
	}
}

func TestLDAPFilterInjection(t *testing.T) {
	client, runner := newLDAPForTest("pw")
	// A login crafted to widen the search must arrive escaped, so it matches
	// nothing instead of everyone.
	if _, err := client.Authenticate(context.Background(), "*)(objectClass=*", "pw"); err != nil {
		// The flow may still fail at the bind; what matters is the filter.
		t.Logf("authenticate returned %v", err)
	}
	joined := strings.Join(runner.log, "\n")
	if strings.Contains(joined, ")(objectClass=*)") {
		t.Fatalf("the filter was not escaped:\n%s", joined)
	}
	if !strings.Contains(joined, `\2a\29`) {
		t.Fatalf("expected an escaped filter, got:\n%s", joined)
	}
}

func TestLDAPNotConfigured(t *testing.T) {
	client := NewLDAP(LDAPConfig{}, &fakeLDAP{})
	if client.Configured() {
		t.Fatal("an empty config must not count as configured")
	}
	if _, err := client.Authenticate(context.Background(), "u", "p"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("want ErrInvalidCredentials, got %v", err)
	}
}
