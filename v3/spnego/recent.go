package spnego

import "sync"

// recent remembers the latest entries: at least limit, and at most twice as many. It forgets
// by dropping the older half at once, so the cost does not depend on what callers put in.
type recent[K comparable, V any] struct {
	limit int
	mu    sync.Mutex
	newer map[K]V
	older map[K]V
}

func (r *recent[K, V]) put(key K, value V) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.add(key, value)
}

func (r *recent[K, V]) add(key K, value V) {
	if len(r.newer) >= r.limit {
		r.older, r.newer = r.newer, nil
	}
	if r.newer == nil {
		r.newer = make(map[K]V)
	}
	r.newer[key] = value
}

// get counts as use, and an entry in use is not forgotten.
func (r *recent[K, V]) get(key K) (value V, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if value, ok = r.newer[key]; ok {
		return value, true
	}
	if value, ok = r.older[key]; ok {
		r.add(key, value)
	}
	return value, ok
}

// take returns an entry and removes it.
func (r *recent[K, V]) take(key K) (value V, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if value, ok = r.newer[key]; !ok {
		value, ok = r.older[key]
	}
	delete(r.newer, key)
	delete(r.older, key)
	return value, ok
}
