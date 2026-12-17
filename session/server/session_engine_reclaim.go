package server

import (
	"slices"

	"github.com/stacklok/mecatl/engine/session"
)

// Reclaiming per-session engines this process does not own.
//
// With a session lease wired, several processes can register an engine for the
// same session: the one that served CreateSession builds it, and the lease
// owner that runs its turns hydrates its own. CloseSession reaches only the
// process that serves it, so every other process would keep its engine, and
// count it against MaxSessionEngines, until it restarted. A process holding
// neither a valid lease nor a local run for a session owns nothing for it that
// a restart would not also drop, so its engine and process-local session state
// are released here: after SessionEngineIdleTimeout without use, and least
// recently used first when the registry is full. A later run on this process
// rebuilds through the same rehydration path a restart takes.

// sessionUnownedLocked reports whether this process may release its local state
// for id: leasing is in force, it holds no valid lease and no run for id, no
// create is reserving id, and nothing connection-scoped that rehydration cannot
// rebuild is registered (an environment override, client MCP specs) nor any
// authorization expiry. The caller holds s.mu.
func (s *Service) sessionUnownedLocked(id session.SessionID) bool {
	if s.cfg.SessionLease == nil || s.leaseDisabled || s.closed {
		return false
	}
	if h, held := s.heldLeases[id]; held && h.valid {
		return false
	}
	if _, live := s.runs[id]; live {
		return false
	}
	if _, reserved := s.reservedIDs[id]; reserved {
		return false
	}
	if _, ok := s.sessionEnvironments[id]; ok {
		return false
	}
	if _, ok := s.sessionEnvironmentCloses[id]; ok {
		return false
	}
	if _, ok := s.clientMCPSpecs[id]; ok {
		return false
	}
	if _, ok := s.authorizationExpiry[id]; ok {
		return false
	}
	return true
}

// detachUnownedSessionLocal releases this process's local state for id when
// sessionUnownedLocked still holds and, for want != nil, want is still the
// registered engine. The caller holds runEntryMu and brokerMu for id, which
// excludes run admission, lease installation by run entry and management
// mutations, and engine rebuilds. The lost-owner tombstone and lease
// bookkeeping are left untouched.
func (s *Service) detachUnownedSessionLocal(id session.SessionID, want *sessionEngine) bool {
	return s.releaseSessionLocal(id, func() bool {
		if want != nil && s.sessionEngines[id] != want {
			return false
		}
		return s.sessionUnownedLocked(id)
	})
}

// evictUnownedSessionEngine is detachUnownedSessionLocal for a caller holding
// no per-session locks. It never waits: an id another caller has locked is in
// use, so it is skipped.
func (s *Service) evictUnownedSessionEngine(id session.SessionID, want *sessionEngine) bool {
	unlockEntry, ok := s.runEntryMu.tryLock(id)
	if !ok {
		return false
	}
	defer unlockEntry()
	unlockBroker, ok := s.brokerMu.tryLock(id)
	if !ok {
		return false
	}
	defer unlockBroker()
	return s.detachUnownedSessionLocal(id, want)
}

// reclaimSessionEngines releases engines of sessions this process does not
// own. Unforced, it runs at most once per quarter idle timeout and releases
// engines idle for at least SessionEngineIdleTimeout. Forced (the registry is
// full), it also releases the least recently used unowned engines, a batch so
// a full registry is not rescanned on every create. It returns how many it
// released.
func (s *Service) reclaimSessionEngines(force bool) int {
	idle := s.cfg.SessionEngineIdleTimeout
	now := s.cfg.Now()
	type candidate struct {
		id session.SessionID
		se *sessionEngine
		at int64
	}
	s.mu.Lock()
	if s.cfg.SessionLease == nil || s.leaseDisabled || s.closed {
		s.mu.Unlock()
		return 0
	}
	if !force && (idle <= 0 || now.Sub(s.lastEngineReclaim) < idle/4) {
		s.mu.Unlock()
		return 0
	}
	s.lastEngineReclaim = now
	var candidates []candidate
	for id, se := range s.sessionEngines {
		if s.sessionUnownedLocked(id) {
			candidates = append(candidates, candidate{id: id, se: se, at: se.lastUsed.UnixNano()})
		}
	}
	s.mu.Unlock()
	if len(candidates) == 0 {
		return 0
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		switch {
		case a.at < b.at:
			return -1
		case a.at > b.at:
			return 1
		}
		return 0
	})
	batch := 0
	if force {
		batch = max(1, s.cfg.MaxSessionEngines/16)
	}
	released := 0
	for _, c := range candidates {
		stale := idle > 0 && now.UnixNano()-c.at >= idle.Nanoseconds()
		if !stale && released >= batch {
			break
		}
		if s.evictUnownedSessionEngine(c.id, c.se) {
			released++
		}
	}
	return released
}

// sessionEnginesFull is the pre-check every per-session engine build runs
// before the factory. It first lets unowned engines go (idle ones
// periodically, the least recently used ones when full) and reports whether the
// registry is still at MaxSessionEngines. The authoritative check remains the
// one under s.mu at registration (see lockMakingEngineRoom).
func (s *Service) sessionEnginesFull() bool {
	s.reclaimSessionEngines(false)
	s.mu.Lock()
	full := len(s.sessionEngines) >= s.cfg.MaxSessionEngines
	s.mu.Unlock()
	if full {
		s.makeEngineRoom()
		s.mu.Lock()
		full = len(s.sessionEngines) >= s.cfg.MaxSessionEngines
		s.mu.Unlock()
	}
	return full
}

// lockMakingEngineRoom acquires s.mu for an authoritative registration check.
// If the registry is full it first releases unowned engines with s.mu dropped,
// so concurrent creates that all passed the pre-check are not refused while
// releasable engines remain. The caller's own cap check under the returned
// lock stays authoritative.
func (s *Service) lockMakingEngineRoom() {
	s.mu.Lock()
	if len(s.sessionEngines) < s.cfg.MaxSessionEngines {
		return
	}
	s.mu.Unlock()
	s.makeEngineRoom()
	s.mu.Lock()
}

// makeEngineRoom releases least recently used unowned engines until the
// registry is below MaxSessionEngines or none can be released.
func (s *Service) makeEngineRoom() {
	for {
		s.mu.Lock()
		full := len(s.sessionEngines) >= s.cfg.MaxSessionEngines
		s.mu.Unlock()
		if !full || s.reclaimSessionEngines(true) == 0 {
			return
		}
	}
}
