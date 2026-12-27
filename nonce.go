package backend

import (
	"context"
	"sync"
	"time"

	"github.com/farther-shore/backend-go/internal/wire"
)

// NonceStore remembers accepted request ids so a replayed request is refused.
//
// The default store is in memory, so replay protection covers one process. To
// cover several replicas, pass a shared store through [WithNonceStore], such
// as one backed by an atomic set-if-absent with an expiry of
// [NonceRetention].
type NonceStore interface {
	// CheckAndRemember reports whether id was already seen within
	// [NonceRetention], and remembers it if not. An error refuses the request: a store
	// that cannot answer never lets a request through.
	CheckAndRemember(ctx context.Context, id string) (seen bool, err error)
}

// NonceRetention is how long a [NonceStore] must remember an accepted
// request id: 70 seconds, the signature window plus the clock-skew allowance
// on both sides. A request can be accepted as early as 5 seconds before its
// signed time and as late as 65 seconds after it. A store that forgets an id
// sooner lets a captured request be replayed once more just before its
// signature expires.
const NonceRetention = (wire.SignatureWindowSeconds + 2*wire.ClockSkewSeconds) * time.Second

const (
	defaultNonceMaxEntries = 250_000
	defaultNonceTTL        = NonceRetention
)

// MemoryNonceStore is the default, in-process [NonceStore]. It is safe for
// concurrent use, and splits its ids across independently locked shards so
// requests on different cores rarely wait on each other.
type MemoryNonceStore struct {
	ttl    time.Duration
	now    func() time.Time
	shards [nonceShards]nonceShard
}

const nonceShards = 64

type nonceShard struct {
	mu         sync.Mutex
	maxEntries int
	seen       map[string]time.Time
	// order holds ids in insertion order, oldest first, for expiry.
	order []nonceEntry
	// Keeps shards on separate cache lines, so one core locking its shard
	// does not slow another core locking the next one.
	_ [64]byte
}

type nonceEntry struct {
	id string
	at time.Time
}

// NewMemoryNonceStore returns an in-process store with the default limits:
// 250,000 ids, each remembered for as long as its signature could still be
// accepted.
func NewMemoryNonceStore() *MemoryNonceStore {
	store := &MemoryNonceStore{ttl: defaultNonceTTL, now: time.Now}
	for i := range store.shards {
		store.shards[i].maxEntries = defaultNonceMaxEntries / nonceShards
		store.shards[i].seen = make(map[string]time.Time)
	}
	return store
}

func (s *MemoryNonceStore) shard(id string) *nonceShard {
	// FNV-1a, inlined so the lookup allocates nothing.
	hash := uint32(2166136261)
	for i := 0; i < len(id); i++ {
		hash = (hash ^ uint32(id[i])) * 16777619
	}
	return &s.shards[hash%nonceShards]
}

// CheckAndRemember implements [NonceStore]. When the store is full of
// unexpired ids it reports every new id as seen, refusing requests rather
// than forgetting ones it must still reject.
func (s *MemoryNonceStore) CheckAndRemember(_ context.Context, id string) (bool, error) {
	shard := s.shard(id)
	at := s.now()
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if previous, ok := shard.seen[id]; ok {
		if at.Sub(previous) <= s.ttl {
			return true, nil
		}
		delete(shard.seen, id)
	}
	shard.evictExpired(at, s.ttl)
	if len(shard.seen) >= shard.maxEntries {
		return true, nil
	}
	shard.seen[id] = at
	shard.order = append(shard.order, nonceEntry{id: id, at: at})
	return false, nil
}

// Len returns the number of ids currently remembered.
func (s *MemoryNonceStore) Len() int {
	total := 0
	for i := range s.shards {
		s.shards[i].mu.Lock()
		total += len(s.shards[i].seen)
		s.shards[i].mu.Unlock()
	}
	return total
}

func (s *nonceShard) evictExpired(at time.Time, ttl time.Duration) {
	drop := 0
	for _, entry := range s.order {
		if at.Sub(entry.at) <= ttl {
			break
		}
		// An id that expired and was accepted again has a newer entry later in
		// the queue; only the entry that matches the stored time owns the id.
		if stored, ok := s.seen[entry.id]; ok && stored.Equal(entry.at) {
			delete(s.seen, entry.id)
		}
		drop++
	}
	// Reslicing is enough: the next append that outgrows the backing array
	// copies only the live tail and frees the expired head.
	s.order = s.order[drop:]
}

// refreshLimiter admits at most one configuration refresh per key per window,
// so a flood of requests naming unknown routes cannot fan out to the
// platform.
type refreshLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	maxKeys int
	now     func() time.Time
	last    map[string]time.Time
	order   []string
}

func newRefreshLimiter() *refreshLimiter {
	return &refreshLimiter{
		window:  30 * time.Second,
		maxKeys: 64,
		now:     time.Now,
		last:    make(map[string]time.Time),
	}
}

func (l *refreshLimiter) tryAcquire(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if last, ok := l.last[key]; ok {
		if now.Sub(last) < l.window {
			return false
		}
		for i, existing := range l.order {
			if existing == key {
				l.order = append(l.order[:i], l.order[i+1:]...)
				break
			}
		}
	}
	l.last[key] = now
	l.order = append(l.order, key)
	for len(l.order) > l.maxKeys {
		delete(l.last, l.order[0])
		l.order = l.order[1:]
	}
	return true
}
