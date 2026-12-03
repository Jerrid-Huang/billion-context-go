package tokenize

import (
	"container/list"
	"crypto/sha256"
	"sync"
	"unsafe"
)

// tokenCacheVersion is part of every cache key. Bump it whenever the token
// counting rules change so stale entries from an older build can never be
// observed by a newer one.
const tokenCacheVersion byte = 1

const (
	// tokenCacheMaxEntries bounds the in-memory L1 cache. Entries are small
	// (a 32-byte digest plus an int and LRU links); 100k entries stay in the
	// low tens of megabytes.
	tokenCacheMaxEntries = 100_000
	// tokenCacheMinBytes avoids hashing and locking for short strings whose
	// token count is cheaper to compute than a cache lookup.
	tokenCacheMinBytes = 64
)

type tokenCacheKey struct {
	version byte
	sum     [sha256.Size]byte
}

type tokenCacheEntry struct {
	key    tokenCacheKey
	tokens int
}

// tokenLRU is a bounded, process-wide cache of content hash to token count.
// The value depends only on the text and the tokenizer version, so sharing it
// across sessions is safe. It never holds the text itself.
type tokenLRU struct {
	mu      sync.Mutex
	max     int
	order   *list.List
	entries map[tokenCacheKey]*list.Element
	hits    uint64
	misses  uint64
	evicted uint64
}

func newTokenLRU(max int) *tokenLRU {
	return &tokenLRU{
		max:     max,
		order:   list.New(),
		entries: make(map[tokenCacheKey]*list.Element, max),
	}
}

func (c *tokenLRU) lookup(key tokenCacheKey) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.entries[key]
	if !ok {
		c.misses++
		return 0, false
	}
	c.order.MoveToFront(element)
	c.hits++
	return element.Value.(*tokenCacheEntry).tokens, true
}

func (c *tokenLRU) store(key tokenCacheKey, tokens int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.entries[key]; ok {
		element.Value.(*tokenCacheEntry).tokens = tokens
		c.order.MoveToFront(element)
		return
	}
	element := c.order.PushFront(&tokenCacheEntry{key: key, tokens: tokens})
	c.entries[key] = element
	for c.max > 0 && c.order.Len() > c.max {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*tokenCacheEntry).key)
		c.evicted++
	}
}

func (c *tokenLRU) snapshot() TokenCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return TokenCacheStats{
		Hits:      c.hits,
		Misses:    c.misses,
		Entries:   len(c.entries),
		Evictions: c.evicted,
	}
}

var defaultTokenCache = newTokenLRU(tokenCacheMaxEntries)

// TokenCacheStats is a point-in-time view of the L1 token cache.
type TokenCacheStats struct {
	Hits      uint64
	Misses    uint64
	Entries   int
	Evictions uint64
}

// CacheStats reports the current L1 token cache counters.
func CacheStats() TokenCacheStats {
	return defaultTokenCache.snapshot()
}

// CachedCountTokens is DefaultCountTokens with a bounded process-wide L1 cache
// keyed by a content hash. ASCII input skips the cache because the count is
// already a single pass over bytes; short non-ASCII input skips it because the
// hash and lock cost more than the count.
func CachedCountTokens(text string) int {
	if text == "" {
		return 0
	}
	if tokens, ok := asciiTokenCount(text); ok {
		return tokens
	}
	if len(text) < tokenCacheMinBytes {
		return countTokensSlow(text)
	}
	key := tokenCacheKeyFor(text)
	if tokens, ok := defaultTokenCache.lookup(key); ok {
		return tokens
	}
	tokens := countTokensSlow(text)
	defaultTokenCache.store(key, tokens)
	return tokens
}

// identityTokens memoizes token counts by message identity. Callers may only
// pass an id that is a content hash of text (the wire projections mint one), so
// the same id always describes the same text. This skips re-scanning the whole
// transcript on every turn, when the text cache would still have to hash it.
const identityTokenCacheMaxEntries = 131072

type identityTokenLRU struct {
	mu      sync.Mutex
	entries map[string]int
}

var identityTokens = &identityTokenLRU{entries: make(map[string]int, identityTokenCacheMaxEntries)}

func (c *identityTokenLRU) lookup(id string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tokens, ok := c.entries[id]
	return tokens, ok
}

func (c *identityTokenLRU) store(id string, tokens int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= identityTokenCacheMaxEntries {
		for key := range c.entries {
			delete(c.entries, key)
			break
		}
	}
	c.entries[id] = tokens
}

// CachedCountTokensByID is CachedCountTokens for an inbound message whose id is
// the content hash of text. Short ids and short text fall back to the text path.
func CachedCountTokensByID(id, text string) int {
	if len(id) < 34 || id[0] != 'h' || id[1] != '_' || len(text) < tokenCacheMinBytes {
		return CachedCountTokens(text)
	}
	if tokens, ok := identityTokens.lookup(id); ok {
		return tokens
	}
	tokens := CachedCountTokens(text)
	identityTokens.store(id, tokens)
	return tokens
}

// tokenCacheKeyFor hashes text without copying it to a []byte. The slice
// aliases the immutable string; sha256.Sum256 only reads it and never retains
// it, so no mutation is possible.
func tokenCacheKeyFor(text string) tokenCacheKey {
	var sum [sha256.Size]byte
	if len(text) > 0 {
		sum = sha256.Sum256(unsafe.Slice(unsafe.StringData(text), len(text)))
	}
	return tokenCacheKey{version: tokenCacheVersion, sum: sum}
}
