package clispec

import (
	"strings"
	"testing"
)

func TestPrepareSearchDirectsTranscriptRequestsToExport(t *testing.T) {
	t.Parallel()

	input := newSearchInput()
	input.ConversationID = "claude:abc"
	input.Query = "  "
	input.Roles = "user"
	input.Limit = 200

	_, err := prepareSearch(input)
	if err == nil || !strings.Contains(err.Error(), "clyde conversation export") ||
		!strings.Contains(err.Error(), "clyde_export_transcript") {
		t.Fatalf("search by ID without a query or window should suggest export, got %v", err)
	}
}

// TestPrepareSearchUsesConversationIDPositional proves the optional
// conversation_id positional scopes search and read modes.
func TestPrepareSearchUsesConversationIDPositional(t *testing.T) {
	t.Parallel()

	searchPayload, err := prepareSearch(searchInput{
		Query:          "auth timeout",
		ConversationID: "claude:abc",
		Limit:          20,
		Window:         5,
		Around:         -1,
	})
	if err != nil {
		t.Fatalf("prepare scoped search: %v", err)
	}

	if searchPayload.Mode != searchModeDiscover {
		t.Fatalf("mode = %v, want discover", searchPayload.Mode)
	}

	if searchPayload.SearchOpts.ConversationID != "claude:abc" {
		t.Fatalf("conversation id = %q, want claude:abc", searchPayload.SearchOpts.ConversationID)
	}

	readPayload, err := prepareSearch(searchInput{
		ConversationID: "claude:abc",
		Limit:          20,
		Window:         5,
		Around:         0,
	})
	if err != nil {
		t.Fatalf("prepare read: %v", err)
	}

	if readPayload.Mode != searchModeReadWindow {
		t.Fatalf("mode = %v, want context window", readPayload.Mode)
	}
}

// TestPrepareSearchCarriesOffset proves paging applies to search and browse
// modes from the shared --offset flag.
func TestPrepareSearchCarriesOffset(t *testing.T) {
	t.Parallel()

	searchPayload, err := prepareSearch(searchInput{
		Query:  "auth timeout",
		Limit:  20,
		Offset: 40,
		Window: 5,
		Around: -1,
	})
	if err != nil {
		t.Fatalf("prepare search: %v", err)
	}

	if searchPayload.SearchOpts.Offset != 40 {
		t.Fatalf("search offset = %d, want 40", searchPayload.SearchOpts.Offset)
	}

	browsePayload, err := prepareSearch(searchInput{
		Limit:  20,
		Offset: 40,
		Window: 5,
		Around: -1,
	})
	if err != nil {
		t.Fatalf("prepare browse: %v", err)
	}

	if browsePayload.ListOpts.Offset != 40 {
		t.Fatalf("browse offset = %d, want 40", browsePayload.ListOpts.Offset)
	}
}

// TestPrepareSearchCarriesCursorOnlyWithQuery proves prepareSearch copies the
// trimmed --cursor value into the search options for a query and rejects a
// cursor in read and browse modes, which have no search to continue.
func TestPrepareSearchCarriesCursorOnlyWithQuery(t *testing.T) {
	t.Parallel()

	searchPayload, err := prepareSearch(searchInput{
		Query:  "auth timeout",
		Cursor: " page-two ",
		Limit:  20,
		Window: 5,
		Around: -1,
	})
	if err != nil {
		t.Fatalf("prepare search: %v", err)
	}

	if searchPayload.SearchOpts.Cursor != "page-two" {
		t.Fatalf("search cursor = %q, want page-two", searchPayload.SearchOpts.Cursor)
	}

	if _, err := prepareSearch(searchInput{
		ConversationID: "claude:abc",
		Cursor:         "page-two",
		Limit:          20,
		Window:         5,
		Around:         0,
	}); err == nil {
		t.Fatal("prepare read with a cursor succeeded, want an error")
	}

	if _, err := prepareSearch(searchInput{
		Cursor: "page-two",
		Limit:  20,
		Window: 5,
		Around: -1,
	}); err == nil {
		t.Fatal("prepare browse with a cursor succeeded, want an error")
	}
}
