package session

import (
	"sync"
	"time"

	"siri-proxy/internal/protocol"
)

const (
	// DefaultTTL matches Apple Intelligence's session expires_after (600 seconds).
	DefaultTTL        = 10 * time.Minute
	maxStoredSessions = 512
)

// Record stores multi-turn conversation state keyed by Apple session ID (e.g. sess_...).
type Record struct {
	ID         string
	Feature    string
	Mode       protocol.RequestMode
	Messages   []protocol.Message
	CreatedAt  time.Time
	LastActive time.Time
}

// Store is a bounded, concurrency-safe in-memory TTL store for multi-turn Apple Intelligence sessions.
type Store struct {
	mu       sync.RWMutex
	sessions map[string]*Record
	ttl      time.Duration
	now      func() time.Time
}

// NewStore creates a session store with the given sliding expiration TTL.
func NewStore(ttl time.Duration) *Store {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Store{
		sessions: make(map[string]*Record),
		ttl:      ttl,
		now:      time.Now,
	}
}

func (s *Store) Get(id string) (*Record, bool) {
	if id == "" {
		return nil, false
	}
	now := s.now()
	s.mu.RLock()
	rec, ok := s.sessions[id]
	if !ok || now.Sub(rec.LastActive) > s.ttl {
		s.mu.RUnlock()
		return nil, false
	}
	cp := cloneRecord(rec)
	s.mu.RUnlock()
	return cp, true
}

func (s *Store) Save(id, feature string, mode protocol.RequestMode, messages []protocol.Message) {
	if id == "" {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()

	for k, v := range s.sessions {
		if now.Sub(v.LastActive) > s.ttl {
			delete(s.sessions, k)
		}
	}
	if _, exists := s.sessions[id]; !exists && len(s.sessions) >= maxStoredSessions {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range s.sessions {
			if oldestKey == "" || v.LastActive.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.LastActive
			}
		}
		if oldestKey != "" {
			delete(s.sessions, oldestKey)
		}
	}

	createdAt := now
	if prev, ok := s.sessions[id]; ok {
		createdAt = prev.CreatedAt
	}
	s.sessions[id] = &Record{
		ID:         id,
		Feature:    feature,
		Mode:       mode,
		Messages:   cloneMessages(messages),
		CreatedAt:  createdAt,
		LastActive: now,
	}
}

func (s *Store) Delete(id string) bool {
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, existed := s.sessions[id]
	delete(s.sessions, id)
	return existed
}

// HasAssistantTurn reports whether messages already include at least one assistant turn.
func HasAssistantTurn(messages []protocol.Message) bool {
	for _, m := range messages {
		if m.Role == "assistant" {
			return true
		}
	}
	return false
}

func cloneRecord(rec *Record) *Record {
	return &Record{
		ID:         rec.ID,
		Feature:    rec.Feature,
		Mode:       rec.Mode,
		Messages:   cloneMessages(rec.Messages),
		CreatedAt:  rec.CreatedAt,
		LastActive: rec.LastActive,
	}
}

func cloneMessages(msgs []protocol.Message) []protocol.Message {
	out := make([]protocol.Message, len(msgs))
	for i, m := range msgs {
		parts := make([]protocol.Part, len(m.Parts))
		copy(parts, m.Parts)
		out[i] = protocol.Message{Role: m.Role, Parts: parts}
	}
	return out
}
