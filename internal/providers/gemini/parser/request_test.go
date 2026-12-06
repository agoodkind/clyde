package parser

import (
	"context"
	"path/filepath"
	"testing"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/providerid"
	geministore "goodkind.io/clyde/internal/providers/gemini/store"
)

func TestResolveRequestID(t *testing.T) {
	geminiHome := t.TempDir()
	t.Setenv(geministore.EnvGeminiHome, geminiHome)

	const (
		convA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		convB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	)

	cliRoot := filepath.Join(geminiHome, "antigravity-cli")
	dbA := filepath.Join(cliRoot, "conversations", convA+".db")
	dbB := filepath.Join(cliRoot, "conversations", convB+".db")

	createTestTrajectoryDB(
		t,
		dbA,
		convA,
		"",
		"Prompt A",
		"gemini-4-neon",
		convA+"-0",
		"Wr8Ua7K1Avjam9cPwIew-Ak",
	)
	// Forked conversation B copies pre-fork request ID convA-0 into its own DB.
	createTestTrajectoryDB(
		t,
		dbB,
		convB,
		convA,
		"Prompt B",
		"gemini-4-neon",
		convA+"-0",
		"resp-b-unique",
	)

	geminiParser := New()
	candidates, err := geminiParser.Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	for _, candidate := range candidates {
		_, _ = geminiParser.ScanRecord(candidate.Path, candidate.Stamp)
	}

	// Pre-fork request ID carried by both parent A and forked child B must be ambiguous.
	ambiguous, err := geminiParser.ResolveRequestID(
		context.Background(),
		convA+"-0",
		conversation.RequestLookupOptions{AllowFullScan: false},
	)
	if err != nil {
		t.Fatalf("ResolveRequestID(ambiguous) error: %v", err)
	}

	if ambiguous.Found ||
		ambiguous.Reason != conversation.RequestNotFoundReasonAmbiguousConversation {
		t.Fatalf("ambiguous match = %+v, want Found=false Reason=ambiguous_conversation", ambiguous)
	}

	// Full scan resolves Google response ID uniquely to convA.
	fullMatch, err := geminiParser.ResolveRequestID(
		context.Background(),
		"Wr8Ua7K1Avjam9cPwIew-Ak",
		conversation.RequestLookupOptions{AllowFullScan: true},
	)
	if err != nil {
		t.Fatalf("ResolveRequestID(fullScan) error: %v", err)
	}

	if !fullMatch.Found || fullMatch.Provider != providerid.ProviderGemini ||
		fullMatch.NativeConversationID != convA ||
		fullMatch.Origin != conversation.RequestOriginFullScan {
		t.Fatalf("fullMatch = %+v, want Found=true NativeID=%s Origin=full_scan", fullMatch, convA)
	}

	// Single-owner bounded live lookup resolves convB directly.
	const convC = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	dbC := filepath.Join(cliRoot, "conversations", convC+".db")
	createTestTrajectoryDB(t, dbC, convC, "", "Prompt C", "gemini-4-neon", convC+"-0", "resp-c")

	liveMatch, err := geminiParser.ResolveRequestID(
		context.Background(),
		convC+"-0",
		conversation.RequestLookupOptions{AllowFullScan: false},
	)
	if err != nil {
		t.Fatalf("ResolveRequestID(live) error: %v", err)
	}

	if !liveMatch.Found || liveMatch.NativeConversationID != convC ||
		liveMatch.Origin != conversation.RequestOriginLive {
		t.Fatalf("liveMatch = %+v, want Found=true NativeID=%s Origin=live", liveMatch, convC)
	}

	// An unreadable candidate database must outrank a single match so lookup
	// returns inconclusive instead of risking a false unique match on a fork.
	const convD = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	dbD := filepath.Join(cliRoot, "conversations", convD+".db")
	writeTestFile(t, dbD, "not a sqlite database")

	inconclusive, err := geminiParser.ResolveRequestID(
		context.Background(),
		"resp-c",
		conversation.RequestLookupOptions{AllowFullScan: true},
	)
	if err != nil {
		t.Fatalf("ResolveRequestID(inconclusive) error: %v", err)
	}

	if inconclusive.Found ||
		inconclusive.Reason != conversation.RequestNotFoundReasonInconclusive {
		t.Fatalf(
			"inconclusive = %+v, want Found=false Reason=inconclusive",
			inconclusive,
		)
	}
}
