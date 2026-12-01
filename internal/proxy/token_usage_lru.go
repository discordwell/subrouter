package proxy

import (
	"container/list"
	"hash/maphash"
)

// tokenUsageLRU is a bounded map from a key's hash to a value. A lookup
// moves the key to the front, and adding a key past max forgets the least
// recently seen one, so every step is constant time. The recorder's mu
// guards it.
type tokenUsageLRU[V any] struct {
	seed  maphash.Seed
	max   int
	index map[uint64]*list.Element
	order *list.List
}

type tokenUsageLRUEntry[V any] struct {
	hash  uint64
	value V
}

func newTokenUsageLRU[V any](max int) *tokenUsageLRU[V] {
	return &tokenUsageLRU[V]{seed: maphash.MakeSeed(), max: max, index: map[uint64]*list.Element{}, order: list.New()}
}

// get returns key's value, moved to the front, or nil when it is not kept.
func (l *tokenUsageLRU[V]) get(key string) *V {
	element, found := l.index[maphash.String(l.seed, key)]
	if !found {
		return nil
	}
	l.order.MoveToFront(element)
	return &element.Value.(*tokenUsageLRUEntry[V]).value
}

// put keeps a key get did not find, at the front.
func (l *tokenUsageLRU[V]) put(key string, value V) {
	for l.order.Len() >= l.max {
		oldest := l.order.Back()
		delete(l.index, oldest.Value.(*tokenUsageLRUEntry[V]).hash)
		l.order.Remove(oldest)
	}
	hash := maphash.String(l.seed, key)
	l.index[hash] = l.order.PushFront(&tokenUsageLRUEntry[V]{hash: hash, value: value})
}

func (l *tokenUsageLRU[V]) len() int { return l.order.Len() }
