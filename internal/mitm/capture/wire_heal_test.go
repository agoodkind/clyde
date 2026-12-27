package capture

import (
	"context"
	"testing"
	"time"
)

func TestWireHealRulesPersistAndRetireOnNewerBaseline(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	baseT1 := time.Unix(1700000000, 0)
	baseT2 := time.Unix(1700003600, 0)

	store, err := Open(ctx, Config{Dir: dir}, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := store.StartWriter(ctx); err != nil {
		t.Fatalf("StartWriter: %v", err)
	}

	rule := WireHealRule{
		Provider:          "anthropic",
		Upstream:          "claude-code",
		Model:             "claude-haiku-5-5",
		FlavorSlug:        "claude-code-interactive-default",
		Kind:              WireHealOmitBodyField,
		Target:            "thread",
		Reason:            "thread: Extra inputs are not permitted",
		BaselineUpdatedAt: baseT1.UnixNano(),
	}

	if err := store.PutWireHealRule(ctx, rule); err != nil {
		t.Fatalf("PutWireHealRule first: %v", err)
	}

	if err := store.PutWireHealRule(ctx, rule); err != nil {
		t.Fatalf("PutWireHealRule second: %v", err)
	}

	if err := store.Close(ctx, "reopen test"); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(ctx, Config{Dir: dir}, nil)
	if err != nil {
		t.Fatalf("reopen Open: %v", err)
	}

	if err := reopened.StartWriter(ctx); err != nil {
		t.Fatalf("reopen StartWriter: %v", err)
	}

	t.Cleanup(func() { _ = reopened.Close(ctx, "cleanup") })

	rules, err := reopened.ActiveWireHealRules(
		ctx,
		"anthropic",
		"claude-code",
		"claude-haiku-5-5",
		"claude-code-interactive-default",
		baseT1,
	)
	if err != nil {
		t.Fatalf("ActiveWireHealRules(baseT1): %v", err)
	}

	if len(rules) != 1 {
		t.Fatalf("len(rules) = %d, want 1", len(rules))
	}

	if rules[0].HitCount != 2 || rules[0].Target != "thread" {
		t.Fatalf("rule = %+v, want hit_count=2 target=thread", rules[0])
	}

	retired, err := reopened.ActiveWireHealRules(
		ctx,
		"anthropic",
		"claude-code",
		"claude-haiku-5-5",
		"claude-code-interactive-default",
		baseT2,
	)
	if err != nil {
		t.Fatalf("ActiveWireHealRules(baseT2): %v", err)
	}

	if len(retired) != 0 {
		t.Fatalf("expected 0 rules after baseline advanced to baseT2, got %+v", retired)
	}
}
