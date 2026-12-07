package mitmcontrib_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/mitm/capture"
	claudemitm "goodkind.io/clyde/internal/providers/claude/mitmcontrib"
	"goodkind.io/clyde/internal/wireseed"
)

func TestWireSeedGivesEveryModelAnInteractiveFlavor(t *testing.T) {
	ctx := context.Background()
	store, err := capture.Open(
		ctx,
		capture.Config{DBPath: filepath.Join(t.TempDir(), "capture.db"), Dir: t.TempDir()},
		nil,
	)
	if err != nil {
		t.Fatalf("open capture store: %v", err)
	}

	if err := store.StartWriter(ctx); err != nil {
		t.Fatalf("start capture writer: %v", err)
	}

	t.Cleanup(func() { _ = store.Close(ctx, "test cleanup") })

	seed := claudemitm.WireSeed()
	if err := mitm.SeedBuiltinBaselines(ctx, store, []wireseed.Seed{seed}); err != nil {
		t.Fatalf("SeedBuiltinBaselines: %v", err)
	}

	raw, ok, err := store.CurrentBaseline(ctx, "claude-code")
	if err != nil || !ok {
		t.Fatalf("CurrentBaseline: ok=%v err=%v want a seeded baseline", ok, err)
	}

	snap, err := mitm.DecodeBaselineSnapshot(raw)
	if err != nil {
		t.Fatalf("decode baseline: %v", err)
	}

	interactiveModels := map[string]bool{}

	for _, flavor := range snap.Flavors {
		if !strings.HasPrefix(flavor.Slug, "claude-code-interactive") {
			continue
		}

		for _, vector := range flavor.FeatureVectors {
			interactiveModels[vector.ModelID] = true
		}
	}

	for _, shape := range seed.Shapes {
		if !interactiveModels[shape.Model] {
			t.Errorf("model %q has no interactive flavor in the seeded baseline", shape.Model)
		}
	}
}
