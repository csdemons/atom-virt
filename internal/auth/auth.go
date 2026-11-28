// Package auth holds the pieces atom-virt needs to know who is asking:
// password hashing, roles, capabilities and in-memory sessions.
//
// Passwords use PBKDF2-HMAC-SHA256 from the standard library. bcrypt would be
// nicer, but it is not in the standard library and this project deliberately
// keeps zero dependencies: every extra module is one more thing to vendor into
// a closed network.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Role is what a user is allowed to do at a high level.
type Role string

const (
	RoleAdmin    Role = "admin"
	RoleOperator Role = "operator"
	RoleViewer   Role = "viewer"
)

// Valid reports whether r is a known role.
func (r Role) Valid() bool {
	switch r {
	case RoleAdmin, RoleOperator, RoleViewer:
		return true
	}
	return false
}

// Capability is one write permission. Reads are allowed for any authenticated
// user, so there is no capability for them.
type Capability string

const (
	CapVMs        Capability = "vms:write"
	CapTemplates  Capability = "templates:write"
	CapNetworks   Capability = "networks:write"
	CapDatastores Capability = "datastores:write"
	CapHostNet    Capability = "hostnet:write"
	CapUsers      Capability = "users:admin"
	// CapConsole is separate from read access on purpose: the VNC console is
	// keyboard and mouse control of the guest, not a view of it.
	CapConsole Capability = "console:use"
	// CapPower is start/stop/reboot. Kept apart from editing a machine so a
	// delegated operator can restart a service without redesigning hardware.
	CapPower Capability = "vms:power"
	// CapDelete covers destroying things: machines, templates, networks.
	CapDelete Capability = "delete"
	// CapStorage covers datastores, backups and schedules - everything that
	// touches where the data lives.
	CapStorage Capability = "storage"
)

// Allows reports whether the role may use the capability.
func (r Role) Allows(c Capability) bool {
	switch r {
	case RoleAdmin:
		return true
	case RoleOperator:
		// Operators run machines and templates, but do not reshape the host:
		// networks, datastores and host networking stay with administrators.
		return c == CapVMs || c == CapTemplates || c == CapConsole || c == CapPower
	case RoleViewer:
		// A viewer may look at the inventory and the metrics, nothing more. No
		// console: a VNC session is not a read-only view.
		return false
	}
	return false
}

// Errors returned by this package.
var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrNoSession          = errors.New("no such session")
)

// PBKDF2 parameters. Iterations are a compromise between a slow login and a
// slow brute force; 120k is in the range OWASP recommends for SHA-256.
const (
	iterations = 120000
	keyLen     = 32
	saltLen    = 16
)

// HashPassword returns a hex salt and hash for the password.
func HashPassword(password string) (salt, hash string, err error) {
	raw := make([]byte, saltLen)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("salt: %w", err)
	}
	dk := pbkdf2([]byte(password), raw, iterations, keyLen)
	return hex.EncodeToString(raw), hex.EncodeToString(dk), nil
}

// VerifyPassword reports whether the password matches the stored salt and hash.
// The comparison is constant time.
func VerifyPassword(password, salt, hash string) bool {
	saltRaw, err := hex.DecodeString(salt)
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(hash)
	if err != nil {
		return false
	}
	got := pbkdf2([]byte(password), saltRaw, iterations, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// pbkdf2 implements PBKDF2 (RFC 8018) with HMAC-SHA256.
func pbkdf2(password, salt []byte, iter, length int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	blocks := (length + hashLen - 1) / hashLen

	out := make([]byte, 0, blocks*hashLen)
	u := make([]byte, hashLen)
	var counter [4]byte

	for block := 1; block <= blocks; block++ {
		prf.Reset()
		prf.Write(salt)
		counter[0] = byte(block >> 24)
		counter[1] = byte(block >> 16)
		counter[2] = byte(block >> 8)
		counter[3] = byte(block)
		prf.Write(counter[:])

		out = prf.Sum(out)
		t := out[len(out)-hashLen:]
		copy(u, t)

		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = u[:0]
			u = prf.Sum(u)
			for i := range u {
				t[i] ^= u[i]
			}
		}
	}
	return out[:length]
}

// RandomPassword returns a URL-safe random password of n characters.
func RandomPassword(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("password: %w", err)
	}
	const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, n)
	for i, b := range raw {
		out[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(out), nil
}

// Session is an authenticated browser session.
type Session struct {
	Token   string
	User    string
	Role    Role
	Expires time.Time
}

// SessionStore keeps sessions in memory: a restart logs everyone out, which is
// the right default for a control plane.
type SessionStore struct {
	mu  sync.Mutex
	m   map[string]Session
	ttl time.Duration
	now func() time.Time
}

// NewSessions returns a store whose sessions live for ttl.
func NewSessions(ttl time.Duration) *SessionStore {
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	return &SessionStore{m: make(map[string]Session), ttl: ttl, now: time.Now}
}

// Create starts a session and returns it.
func (s *SessionStore) Create(user string, role Role) (Session, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return Session{}, fmt.Errorf("token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)

	sess := Session{Token: token, User: user, Role: role, Expires: s.now().Add(s.ttl)}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Opportunistically drop expired sessions; there are never many.
	for tok, old := range s.m {
		if s.now().After(old.Expires) {
			delete(s.m, tok)
		}
	}
	s.m[token] = sess
	return sess, nil
}

// Get returns the session for a token.
func (s *SessionStore) Get(token string) (Session, bool) {
	if token == "" {
		return Session{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.m[token]
	if !ok {
		return Session{}, false
	}
	if s.now().After(sess.Expires) {
		delete(s.m, token)
		return Session{}, false
	}
	return sess, true
}

// Delete ends a session.
func (s *SessionStore) Delete(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, token)
}

// DeleteUser drops every session of a user, so removing or demoting an account
// takes effect immediately instead of on the next expiry.
func (s *SessionStore) DeleteUser(user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for tok, sess := range s.m {
		if sess.User == user {
			delete(s.m, tok)
		}
	}
}

// TokenFromHeader extracts a bearer token from an Authorization header.
func TokenFromHeader(header string) string {
	header = strings.TrimSpace(header)
	if len(header) > 7 && strings.EqualFold(header[:7], "bearer ") {
		return strings.TrimSpace(header[7:])
	}
	return ""
}
