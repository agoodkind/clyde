package anthropic

import (
	"strings"
	"sync"

	"goodkind.io/clyde/internal/adapter/openai"
)

const (
	// RequestClassMain labels a top-level Anthropic request class.
	RequestClassMain = "main"
	// RequestClassSubagent labels a subagent Anthropic request class.
	RequestClassSubagent = "subagent"

	// ThreadTypeCreate starts a new server-side Anthropic message thread.
	ThreadTypeCreate = "create"
	// ThreadTypeContinue appends a turn to an existing Anthropic message thread.
	ThreadTypeContinue = "continue"

	// LineageMaxConversations caps the number of conversations retained in a
	// LineageTracker.
	LineageMaxConversations = 512
	// LineageMaxMessageIDs caps the number of upstream message IDs retained
	// per conversation.
	LineageMaxMessageIDs = 32
)

// ThreadTypeForLineage returns the Anthropic thread.type value for a turn.
//
// It returns ThreadTypeContinue when previousMessageID is non-empty and
// ThreadTypeCreate when starting a new thread.
//
// Example output:
//
//	"continue"
func ThreadTypeForLineage(previousMessageID string) string {
	if strings.TrimSpace(previousMessageID) != "" {
		return ThreadTypeContinue
	}

	return ThreadTypeCreate
}

// IsSubagentMetadata reports whether client request metadata marks a subagent
// turn.
//
// It checks the subagent flag, parent_agent_id, parentAgentId, agent_role,
// and agent_type fields in metadata.
//
// Example input returning true:
//
//	{"parent_agent_id": "agent-123"}
func IsSubagentMetadata(metadata openai.MetadataValues) bool {
	subagent := strings.ToLower(metadata.FirstString("subagent"))
	if subagent == "true" || subagent == "1" {
		return true
	}

	if metadata.FirstString("parent_agent_id", "parentAgentId") != "" {
		return true
	}

	for _, key := range []string{"agent_role", "agent_type"} {
		if strings.Contains(strings.ToLower(metadata.FirstString(key)), "subagent") {
			return true
		}
	}

	return false
}

// RequestCacheTTL inspects the prompt cache control blocks on req and
// returns the effective cache TTL.
//
// It scans system blocks and message content blocks, returning "1h" whenever
// any cache control block requests a 1-hour lifetime.
//
// Example output:
//
//	"1h"
func RequestCacheTTL(req Request) string {
	ttl := ""

	for _, block := range req.SystemBlocks {
		if block.CacheControl == nil || block.CacheControl.TTL == "" {
			continue
		}

		if block.CacheControl.TTL == "1h" {
			return "1h"
		}

		if ttl == "" {
			ttl = block.CacheControl.TTL
		}
	}

	for _, msg := range req.Messages {
		for _, block := range msg.Content {
			if block.CacheControl == nil || block.CacheControl.TTL == "" {
				continue
			}

			if block.CacheControl.TTL == "1h" {
				return "1h"
			}

			if ttl == "" {
				ttl = block.CacheControl.TTL
			}
		}
	}

	return ttl
}

// LineageSnapshot is an immutable view of the upstream Anthropic message IDs
// recorded for a conversation.
type LineageSnapshot struct {
	PreviousMessageID  string
	PreviousMessageIDs []string
}

type lineageEntry struct {
	lastMessageID string
	messageIDs    []string
}

// LineageTracker records bounded per-conversation Anthropic upstream message
// IDs so follow-up turns can populate thread, diagnostics, and data_flow
// lineage fields.
type LineageTracker struct {
	mu      sync.Mutex
	entries map[string]*lineageEntry
	order   []string
}

// NewLineageTracker constructs an empty LineageTracker.
//
// The returned tracker allocates its internal map lazily on the first Record
// call and enforces LineageMaxConversations and LineageMaxMessageIDs.
//
// Example output state:
//
//	LineageSnapshot{
//		PreviousMessageID:  "msg_01",
//		PreviousMessageIDs: []string{"msg_01"},
//	}
func NewLineageTracker() *LineageTracker {
	return &LineageTracker{
		mu:      sync.Mutex{},
		entries: nil,
		order:   nil,
	}
}

// Record stores messageID as the most recent upstream response ID for
// conversationKey.
//
// Duplicate trailing IDs are skipped, each conversation retains at most
// LineageMaxMessageIDs entries, and the tracker evicts the oldest
// conversation once LineageMaxConversations is reached.
//
// Example snapshot after recording "msg_01" then "msg_02":
//
//	LineageSnapshot{
//		PreviousMessageID:  "msg_02",
//		PreviousMessageIDs: []string{"msg_01", "msg_02"},
//	}
func (t *LineageTracker) Record(conversationKey, messageID string) {
	if t == nil {
		return
	}

	key := strings.TrimSpace(conversationKey)
	msgID := strings.TrimSpace(messageID)
	if key == "" || msgID == "" {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.entries == nil {
		t.entries = make(map[string]*lineageEntry)
	}

	if entry, ok := t.entries[key]; ok && entry != nil {
		entry.lastMessageID = msgID
		if len(entry.messageIDs) == 0 || entry.messageIDs[len(entry.messageIDs)-1] != msgID {
			entry.messageIDs = append(entry.messageIDs, msgID)
			if len(entry.messageIDs) > LineageMaxMessageIDs {
				start := len(entry.messageIDs) - LineageMaxMessageIDs
				trimmed := make([]string, LineageMaxMessageIDs)
				copy(trimmed, entry.messageIDs[start:])
				entry.messageIDs = trimmed
			}
		}

		t.moveToBackLocked(key)

		return
	}

	for len(t.entries) >= LineageMaxConversations && len(t.order) > 0 {
		oldest := t.order[0]
		t.order = t.order[1:]
		delete(t.entries, oldest)
	}

	t.entries[key] = &lineageEntry{
		lastMessageID: msgID,
		messageIDs:    []string{msgID},
	}
	t.order = append(t.order, key)
}

// Lookup returns a copy of the lineage snapshot recorded for
// conversationKey.
//
// It returns a zero LineageSnapshot and false when the tracker is nil, the
// key is blank, or no upstream message ID has been recorded for that key.
//
// Example return value:
//
//	LineageSnapshot{
//		PreviousMessageID:  "msg_01",
//		PreviousMessageIDs: []string{"msg_01"},
//	}
func (t *LineageTracker) Lookup(conversationKey string) (LineageSnapshot, bool) {
	empty := LineageSnapshot{
		PreviousMessageID:  "",
		PreviousMessageIDs: nil,
	}
	if t == nil {
		return empty, false
	}

	key := strings.TrimSpace(conversationKey)
	if key == "" {
		return empty, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	entry, ok := t.entries[key]
	if !ok || entry == nil {
		return empty, false
	}

	ids := make([]string, len(entry.messageIDs))
	copy(ids, entry.messageIDs)

	return LineageSnapshot{
		PreviousMessageID:  entry.lastMessageID,
		PreviousMessageIDs: ids,
	}, true
}

func (t *LineageTracker) moveToBackLocked(key string) {
	for i, existing := range t.order {
		if existing != key {
			continue
		}

		copy(t.order[i:], t.order[i+1:])
		t.order[len(t.order)-1] = key

		return
	}

	t.order = append(t.order, key)
}
