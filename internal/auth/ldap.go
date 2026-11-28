package auth

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Runner executes one command; ldapsearch and ldapwhoami are the only ones
// needed here. Injecting it keeps the whole flow testable without a directory.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner runs a command on the host.
type ExecRunner struct{}

// Run executes the command and returns its combined output.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// LDAPConfig describes how to find and authenticate a person in the directory.
type LDAPConfig struct {
	URL           string // ldaps://dc1.example.ru or ldap://...
	BaseDN        string // dc=example,dc=ru
	BindDN        string // service account used for the search
	BindPassword  string
	UserFilter    string // %s is replaced with the escaped login
	AdminGroup    string // full DN of the group that maps to admin
	OperatorGroup string // full DN of the group that maps to operator
	DefaultRole   Role   // role for an authenticated user in no mapped group
}

// LDAP authenticates against an LDAP or Samba AD (ALD) directory.
//
// It shells out to ldapsearch and ldapwhoami instead of implementing the
// protocol: those tools ship with every Astra installation that talks to ALD,
// they handle TLS and referrals, and a hand-written BER client would be a
// security liability for no benefit.
type LDAP struct {
	cfg LDAPConfig
	run Runner
}

// NewLDAP returns a client. An empty URL means "not configured".
func NewLDAP(cfg LDAPConfig, run Runner) *LDAP {
	if cfg.UserFilter == "" {
		cfg.UserFilter = "(sAMAccountName=%s)"
	}
	if cfg.DefaultRole == "" {
		cfg.DefaultRole = RoleViewer
	}
	return &LDAP{cfg: cfg, run: run}
}

// Configured reports whether a directory is used at all.
func (l *LDAP) Configured() bool {
	return l != nil && l.cfg.URL != "" && l.cfg.BaseDN != ""
}

// Authenticate checks the password against the directory and returns the role
// the user's groups grant.
func (l *LDAP) Authenticate(ctx context.Context, username, password string) (Role, error) {
	if !l.Configured() {
		return "", fmt.Errorf("%w: directory is not configured", ErrInvalidCredentials)
	}
	if strings.TrimSpace(username) == "" || password == "" {
		return "", ErrInvalidCredentials
	}

	dn, groups, err := l.lookup(ctx, username)
	if err != nil {
		return "", err
	}

	// The bind as the user is the actual authentication: the service account's
	// search proves nothing about the password.
	if err := l.bind(ctx, dn, password); err != nil {
		return "", ErrInvalidCredentials
	}
	return l.roleFor(groups), nil
}

// lookup finds the user's DN and group memberships.
func (l *LDAP) lookup(ctx context.Context, username string) (string, []string, error) {
	passwordFile, cleanup, err := tempSecret(l.cfg.BindPassword)
	if err != nil {
		return "", nil, err
	}
	defer cleanup()

	filter := fmt.Sprintf(l.cfg.UserFilter, escapeFilter(username))
	args := []string{"-x", "-H", l.cfg.URL, "-b", l.cfg.BaseDN, "-LLL"}
	if l.cfg.BindDN != "" {
		args = append(args, "-D", l.cfg.BindDN)
		if passwordFile != "" {
			args = append(args, "-y", passwordFile)
		}
	}
	args = append(args, filter, "dn", "memberOf")

	out, err := l.run.Run(ctx, "ldapsearch", args...)
	if err != nil {
		// A failed search is not necessarily a bad password: it may be an
		// unreachable directory. Either way the user cannot be let in, and the
		// caller reports it as invalid credentials.
		return "", nil, ErrInvalidCredentials
	}

	var dn string
	var groups []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "dn:"):
			if dn == "" {
				dn = strings.TrimSpace(strings.TrimPrefix(line, "dn:"))
			}
		case strings.HasPrefix(line, "memberOf:"):
			groups = append(groups, strings.TrimSpace(strings.TrimPrefix(line, "memberOf:")))
		}
	}
	if dn == "" {
		return "", nil, ErrInvalidCredentials
	}
	return dn, groups, nil
}

// bind proves the password by binding as the user himself.
func (l *LDAP) bind(ctx context.Context, dn, password string) error {
	secretFile, cleanup, err := tempSecret(password)
	if err != nil {
		return err
	}
	defer cleanup()
	if secretFile == "" {
		return ErrInvalidCredentials
	}

	args := []string{"-x", "-H", l.cfg.URL, "-D", dn, "-y", secretFile}
	if _, err := l.run.Run(ctx, "ldapwhoami", args...); err != nil {
		return ErrInvalidCredentials
	}
	return nil
}

// roleFor picks the strongest role among the mapped groups.
func (l *LDAP) roleFor(groups []string) Role {
	role := l.cfg.DefaultRole
	has := func(dn string) bool {
		if dn == "" {
			return false
		}
		for _, g := range groups {
			if strings.EqualFold(strings.TrimSpace(g), strings.TrimSpace(dn)) {
				return true
			}
		}
		return false
	}

	if has(l.cfg.AdminGroup) {
		return RoleAdmin
	}
	if has(l.cfg.OperatorGroup) {
		return RoleOperator
	}
	return role
}

// tempSecret writes a password to a private file, which is how the ldap tools
// take secrets without exposing them in the process list.
func tempSecret(secret string) (path string, cleanup func(), err error) {
	if secret == "" {
		return "", func() {}, nil
	}
	f, err := os.CreateTemp("", "atom-virt-ldap-*")
	if err != nil {
		return "", nil, fmt.Errorf("temp secret: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", nil, fmt.Errorf("temp secret mode: %w", err)
	}
	if _, err := f.WriteString(secret); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", nil, fmt.Errorf("temp secret write: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", nil, fmt.Errorf("temp secret close: %w", err)
	}
	return f.Name(), func() { os.Remove(f.Name()) }, nil
}

// escapeFilter escapes a value for an LDAP filter (RFC 4515): without this a
// login like "*)(objectClass=*" would widen the search.
func escapeFilter(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '\\', '*', '(', ')', 0:
			b.WriteString(fmt.Sprintf("\\%02x", r))
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
