package server

import (
	"testing"

	"github.com/stacklok/mecatl/engine/session"
)

type countingAuthorizationTimer struct{ stops int }

func (t *countingAuthorizationTimer) Stop() bool { t.stops++; return true }

// TestStopAuthorizationExpiryForMatchesTheAuthorization: resolving one
// authorization stops the expiry timer only when the timer was armed for that
// authorization. A timer armed for a newer authorization survives a late stop
// for the older one, and the session-wide stop still removes any timer.
func TestStopAuthorizationExpiryForMatchesTheAuthorization(t *testing.T) {
	const id session.SessionID = "expiry-session"
	newer := &countingAuthorizationTimer{}
	s := &Service{authorizationExpiry: map[session.SessionID]*authorizationExpiry{
		id: {authorizationID: "authorization:newer", timer: newer},
	}}

	s.stopAuthorizationExpiryFor(id, "authorization:older")
	if _, ok := s.authorizationExpiry[id]; !ok || newer.stops != 0 {
		t.Fatalf("a stop for an older authorization disarmed the newer timer (present=%v, stops=%d)", ok, newer.stops)
	}

	s.stopAuthorizationExpiryFor(id, "authorization:newer")
	if _, ok := s.authorizationExpiry[id]; ok || newer.stops != 1 {
		t.Fatalf("a stop for the armed authorization left the timer (present=%v, stops=%d)", ok, newer.stops)
	}

	wide := &countingAuthorizationTimer{}
	s.authorizationExpiry[id] = &authorizationExpiry{authorizationID: "authorization:any", timer: wide}
	s.stopAuthorizationExpiry(id)
	if _, ok := s.authorizationExpiry[id]; ok || wide.stops != 1 {
		t.Fatalf("the session-wide stop left the timer (present=%v, stops=%d)", ok, wide.stops)
	}
}
