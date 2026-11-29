package api

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"sync"
	"time"

	"atom-virt/internal/auth"
)

// ticketTTL is how long a WebSocket or EventSource ticket stays valid. It only
// has to survive the moment between "the browser asked" and "the socket is
// open", so it is short on purpose.
const ticketTTL = 30 * time.Second

// ticket is one single-use credential for a socket connection.
type ticket struct {
	name    string
	role    auth.Role
	expires time.Time
}

// tickets holds the short-lived credentials in memory. They never touch disk:
// a restart invalidates them, which is the right behaviour for a one-shot.
type tickets struct {
	mu  sync.Mutex
	m   map[string]ticket
	ttl time.Duration
}

func newTickets(ttl time.Duration) *tickets {
	if ttl <= 0 {
		ttl = ticketTTL
	}
	return &tickets{m: make(map[string]ticket), ttl: ttl}
}

// Issue creates a ticket for a principal and drops the expired ones.
func (t *tickets) Issue(p Principal) (string, time.Time) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}
	}
	value := hex.EncodeToString(raw)
	expiry := time.Now().Add(t.ttl)

	t.mu.Lock()
	defer t.mu.Unlock()
	for key, entry := range t.m {
		if time.Now().After(entry.expires) {
			delete(t.m, key)
		}
	}
	t.m[value] = ticket{name: p.Name, role: p.Role, expires: expiry}
	return value, expiry
}

// Consume returns the principal for a ticket and invalidates it. A ticket works
// exactly once: a value that leaks into a log or a browser history entry is
// useless after the socket it opened was created.
func (t *tickets) Consume(value string) (Principal, bool) {
	if value == "" {
		return Principal{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	entry, ok := t.m[value]
	if !ok {
		return Principal{}, false
	}
	delete(t.m, value)
	if time.Now().After(entry.expires) {
		return Principal{}, false
	}
	return Principal{Name: entry.name, Role: entry.role}, true
}

// handleTicket issues a ticket for the caller. The panel calls it right before
// opening an EventSource or a WebSocket, which cannot set an Authorization
// header.
func (s *Server) handleTicket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	p := PrincipalFrom(r.Context())
	value, expires := s.tickets.Issue(p)
	if value == "" {
		writeError(w, http.StatusInternalServerError, "internal", "не удалось выдать билет")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ticket":     value,
		"expires_at": expires,
	})
}
