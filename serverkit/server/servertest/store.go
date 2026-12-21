package servertest

import (
	"github.com/stacklok/mecatl/engine/adapter/memschedulestore"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/port"
)

// SessionStore is an in-memory session store with a schedule registry: a
// memstore.Store that also answers the ScheduleStore accessor the server's
// schedule manager looks for, as the durable stores do. Tests that need a store
// with schedules, and not a particular backend, use it.
type SessionStore struct {
	*memstore.Store
	schedules *memschedulestore.Store
}

// NewSessionStore returns an empty SessionStore.
func NewSessionStore() *SessionStore {
	return &SessionStore{Store: memstore.New(), schedules: memschedulestore.New()}
}

// ScheduleStore returns the store's schedule registry.
func (s *SessionStore) ScheduleStore() port.ScheduleStore { return s.schedules }
