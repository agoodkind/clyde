// Package compactiondeclaration records single-use compaction declarations.
package compactiondeclaration

import (
	"sync"
	"time"
)

const lifetime = 60 * time.Second

// Store records declarations by canonical conversation ID.
type Store struct {
	mu      sync.Mutex
	now     func() time.Time
	expires map[string]time.Time
	closed  bool
}

// New constructs a declaration store with the supplied clock.
//
// The caller supplies the clock for expiry checks.
//
// Example:
//
//	store := compactiondeclaration.New(time.Now)
//	fmt.Println(store.Pending("claude:session-id")) // false
func New(now func() time.Time) *Store {
	return &Store{mu: sync.Mutex{}, now: now, expires: make(map[string]time.Time), closed: false}
}

// Declare authorizes one compaction for the canonical conversation ID.
//
// Each declaration expires after 60 seconds. Closed stores reject declarations.
//
// Example:
//
//	accepted := store.Declare("claude:session-id")
//	fmt.Println(accepted) // true
func (s *Store) Declare(conversationID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	if s.closed || conversationID == "" {
		return false
	}

	s.expires[conversationID] = s.now().Add(lifetime)

	return true
}

// Pending reports whether a conversation has an unexpired declaration.
//
// This check does not consume the declaration.
//
// Example:
//
//	pending := store.Pending("claude:session-id")
//	fmt.Println(pending) // true
func (s *Store) Pending(conversationID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	_, pending := s.expires[conversationID]

	return !s.closed && pending
}

// Consume removes one unexpired declaration and reports whether it existed.
//
// Concurrent callers can consume each declaration only once.
//
// Example:
//
//	matched := store.Consume("claude:session-id")
//	fmt.Println(matched) // true
func (s *Store) Consume(conversationID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	_, pending := s.expires[conversationID]
	delete(s.expires, conversationID)

	return !s.closed && pending
}

// Close clears declarations and rejects subsequent declarations and matches.
//
// The daemon calls Close during lifecycle quiescence.
//
// Example:
//
//	if err := store.Close(); err != nil {
//		return err
//	}
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	clear(s.expires)

	return nil
}

func (s *Store) prune() {
	now := s.now()

	for conversationID, expiry := range s.expires {
		if !now.Before(expiry) {
			delete(s.expires, conversationID)
		}
	}
}
