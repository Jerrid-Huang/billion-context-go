package rematch

import (
	"sync"
	"sync/atomic"
)

// Request is one active downstream request. Each request has its own rematch flag.
type Request struct {
	rematch atomic.Bool
}

// Rematch reports whether the request must go back to the outer match/render loop.
func (r *Request) Rematch() bool {
	if r == nil {
		return false
	}
	return r.rematch.Load()
}

// Manager owns the process-global block-id and unit-hash to request mappings.
type Manager struct {
	mu    sync.Mutex
	block map[[32]byte]map[*Request]struct{}
	unit  map[[32]byte]map[*Request]struct{}
}

// New creates an empty rematch manager.
func New() *Manager {
	return &Manager{
		block: make(map[[32]byte]map[*Request]struct{}),
		unit:  make(map[[32]byte]map[*Request]struct{}),
	}
}

func add(m map[[32]byte]map[*Request]struct{}, key [32]byte, req *Request) {
	set := m[key]
	if set == nil {
		set = make(map[*Request]struct{})
		m[key] = set
	}
	set[req] = struct{}{}
}

// StartMatch clears this request's block-id mappings, then resets its rematch
// flag. Unit-hash mappings are populated again by the following MapUnitHashes.
func (m *Manager) StartMatch(req *Request) {
	if m == nil || req == nil {
		return
	}
	m.mu.Lock()
	for key, set := range m.block {
		delete(set, req)
		if len(set) == 0 {
			delete(m.block, key)
		}
	}
	req.rematch.Store(false)
	m.mu.Unlock()
}

// MapUnitHashes registers every current unit hash as belonging to req.
func (m *Manager) MapUnitHashes(req *Request, hashes [][32]byte) {
	if m == nil || req == nil {
		return
	}
	m.mu.Lock()
	for _, h := range hashes {
		add(m.unit, h, req)
	}
	m.mu.Unlock()
}

// RegisterMatch registers a successfully matched block id and all nested block
// ids inside it as belonging to req.
func (m *Manager) RegisterMatch(req *Request, blockID [32]byte, nested [][32]byte) {
	if m == nil || req == nil {
		return
	}
	m.mu.Lock()
	add(m.block, blockID, req)
	for _, id := range nested {
		add(m.block, id, req)
	}
	m.mu.Unlock()
}

func (m *Manager) notifyMap(mapping map[[32]byte]map[*Request]struct{}, keys [][32]byte) {
	for _, key := range keys {
		for req := range mapping[key] {
			req.rematch.Store(true)
		}
	}
}

// Compress notifies requests mapped to directly covered unit hashes and block
// ids. The newly created block id is intentionally not included.
func (m *Manager) Compress(unitHashes [][32]byte, blockIDs [][32]byte) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.notifyMap(m.unit, unitHashes)
	m.notifyMap(m.block, blockIDs)
	m.mu.Unlock()
}

// Delete notifies every request mapped to the deleted block id.
func (m *Manager) Delete(blockID [32]byte) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.notifyMap(m.block, [][32]byte{blockID})
	m.mu.Unlock()
}

// Cleanup removes all block-id and unit-hash mappings for req on request exit.
func (m *Manager) Cleanup(req *Request) {
	if m == nil || req == nil {
		return
	}
	m.mu.Lock()
	for key, set := range m.block {
		delete(set, req)
		if len(set) == 0 {
			delete(m.block, key)
		}
	}
	for key, set := range m.unit {
		delete(set, req)
		if len(set) == 0 {
			delete(m.unit, key)
		}
	}
	m.mu.Unlock()
}
