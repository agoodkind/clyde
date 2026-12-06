package geministore

import (
	"context"
	"path/filepath"
	"testing"
)

func TestResolveStoreRootsUsesEnvOverride(t *testing.T) {
	t.Parallel()

	roots, err := ResolveStoreRoots(
		context.Background(),
		func(key string) (string, bool) {
			if key == EnvGeminiHome {
				return "/tmp/custom-gemini", true
			}

			return "", false
		},
	)
	if err != nil {
		t.Fatalf("ResolveStoreRoots() err = %v", err)
	}

	if roots.GeminiHome != "/tmp/custom-gemini" {
		t.Fatalf("GeminiHome = %q, want /tmp/custom-gemini", roots.GeminiHome)
	}

	if len(roots.AntigravityRoots) != 3 {
		t.Fatalf("len(AntigravityRoots) = %d, want 3", len(roots.AntigravityRoots))
	}

	wantNames := []string{"antigravity-cli", "antigravity", "antigravity-ide"}
	for idx, want := range wantNames {
		got := roots.AntigravityRoots[idx]
		if got.Name != want {
			t.Fatalf("root[%d].Name = %q, want %q", idx, got.Name, want)
		}

		wantDir := filepath.Join("/tmp/custom-gemini", want)
		if got.RootDir != wantDir {
			t.Fatalf("root[%d].RootDir = %q, want %q", idx, got.RootDir, wantDir)
		}
	}
}

func TestDecodeWorkspaceURIAndJSONArray(t *testing.T) {
	t.Parallel()

	got := DecodeWorkspaceURI("file:///Users/alice/My%20Repo")
	if got != "/Users/alice/My Repo" {
		t.Fatalf("DecodeWorkspaceURI() = %q, want /Users/alice/My Repo", got)
	}

	paths := ParseWorkspaceURIsJSON(
		`["file:///Users/alice/Sites/clyde","file:///Users/alice/Sites/configs"]`,
	)
	if len(paths) != 2 || paths[0] != "/Users/alice/Sites/clyde" ||
		paths[1] != "/Users/alice/Sites/configs" {
		t.Fatalf("ParseWorkspaceURIsJSON() = %#v", paths)
	}
}
