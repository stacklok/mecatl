package resourcegroup

import (
	engineid "github.com/stacklok/mecatl/engine/id"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// OpenWaiters reports the counted waiters of gid's in-flight open, or -1.
func OpenWaiters(m *Manager, gid groupid.GroupID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slot, ok := m.slots[gid]; ok && slot.state == slotOpening {
		return slot.flight.waiters
	}
	return -1
}

// ManagerClosed reports whether Shutdown has closed m.
func ManagerClosed(m *Manager) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// ResourceLoading reports whether id currently has an in-flight constructor.
func ResourceLoading(g *Group, id engineid.ID) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	slot := g.resources[id]
	return slot != nil && slot.loading != nil
}
