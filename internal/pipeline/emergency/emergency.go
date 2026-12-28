// Package emergency stores in-memory prefix markers for emergency compression.
package emergency

import (
	"crypto/sha256"
	"sync"
)

// Markers is the process-global emergency marker set.
type Markers struct {
	mu    sync.Mutex
	marks map[[32]byte]int
}

func New() *Markers { return &Markers{marks: make(map[[32]byte]int)} }

// Token records the hashes one emergency job added so it can clear exactly
// its own marks when the job finishes.
type Token struct{ hashes [][32]byte }

// PrefixHash returns SHA256 over the raw 32-byte hashes of the first count
// hunits.
func PrefixHash(hashes [][32]byte, count int) [32]byte {
	if count > len(hashes) {
		count = len(hashes)
	}
	buf := make([]byte, 0, count*32)
	for i := 0; i < count; i++ {
		buf = append(buf, hashes[i][:]...)
	}
	return sha256.Sum256(buf)
}

// Mark adds markers for every power-of-two prefix length 1,2,4,... <= len(hashes).
func (m *Markers) Mark(hashes [][32]byte) Token {
	var tok Token
	if m == nil || len(hashes) == 0 {
		return tok
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for p := 1; p <= len(hashes); p <<= 1 {
		h := PrefixHash(hashes, p)
		m.marks[h]++
		tok.hashes = append(tok.hashes, h)
		if p > len(hashes)/2 {
			break
		}
	}
	return tok
}

// Clear removes the markers owned by tok.
func (m *Markers) Clear(tok Token) {
	if m == nil || len(tok.hashes) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range tok.hashes {
		if n := m.marks[h]; n <= 1 {
			delete(m.marks, h)
		} else {
			m.marks[h] = n - 1
		}
	}
}

// Check returns true when the current hunit prefix that should be probed is
// marked as being emergency-compressed. It uses the largest 2^n strictly
// below (2/3)*cunit, with cunit=1 checking prefix length 1.
func (m *Markers) Check(hashes [][32]byte) bool {
	if m == nil || len(hashes) == 0 {
		return false
	}
	p := 1
	for 3*(p*2) < 2*len(hashes) {
		p *= 2
	}
	h := PrefixHash(hashes, p)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.marks[h] > 0
}
