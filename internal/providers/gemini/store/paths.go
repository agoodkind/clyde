package geministore

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	concern = "providers.gemini.store"

	// EnvGeminiHome overrides ~/.gemini for tests and sandboxes.
	EnvGeminiHome = "CLYDE_GEMINI_HOME"

	// ArtifactKindTrajectoryDB identifies a modern Antigravity SQLite DB.
	ArtifactKindTrajectoryDB = "gemini_trajectory_db"
	// ArtifactKindTranscript identifies an Antigravity brain JSONL log.
	ArtifactKindTranscript = "gemini_transcript"
	// ArtifactKindOverview identifies a legacy Antigravity overview.txt log.
	ArtifactKindOverview = "gemini_overview"
	// ArtifactKindCLISession identifies a standalone gemini-cli chat file.
	ArtifactKindCLISession = "gemini_cli_session"
)

// AntigravityRoot identifies one Antigravity data directory under ~/.gemini.
type AntigravityRoot struct {
	Name              string
	RootDir           string
	ConversationsDir  string
	BrainDir          string
	AnnotationsDir    string
	SummariesDBPath   string
	DeduplicationRank int
}

// StoreRoots collects every Gemini and Antigravity directory Clyde inspects.
type StoreRoots struct {
	GeminiHome       string
	AntigravityRoots []AntigravityRoot
	GeminiCLITmpDir  string
}

// ResolveStoreRootsFromEnv resolves Gemini and Antigravity store directories
// using CLYDE_GEMINI_HOME when set, or ~/.gemini otherwise.
//
// Each Antigravity root is ordered by deduplication rank so CLI roots win over
// migrated IDE copies when the same UUID exists in multiple directories.
//
//	roots, err := ResolveStoreRootsFromEnv(ctx)
//	if err != nil {
//		return err
//	}
//	fmt.Println(roots.GeminiHome)
func ResolveStoreRootsFromEnv(ctx context.Context) (StoreRoots, error) {
	return ResolveStoreRoots(ctx, os.LookupEnv)
}

// ResolveStoreRoots resolves Gemini and Antigravity store directories using
// the provided environment lookup function.
//
// Tests inject a custom lookup function to isolate store discovery without
// mutating process environment variables.
//
//	roots, err := ResolveStoreRoots(ctx, lookup)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(roots.AntigravityRoots)) // 3
func ResolveStoreRoots(
	ctx context.Context,
	lookup func(string) (string, bool),
) (StoreRoots, error) {
	geminiHome := ""
	if lookup != nil {
		if value, ok := lookup(EnvGeminiHome); ok {
			geminiHome = strings.TrimSpace(value)
		}
	}

	if geminiHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			slog.WarnContext(
				ctx,
				"providers.gemini.store.home_resolve_failed",
				"concern",
				concern,
				"err",
				err,
			)

			return StoreRoots{
				GeminiHome:       "",
				AntigravityRoots: nil,
				GeminiCLITmpDir:  "",
			}, fmt.Errorf("resolve user home dir for gemini store: %w", err)
		}

		geminiHome = filepath.Join(home, ".gemini")
	}

	geminiHome = filepath.Clean(geminiHome)
	rootNames := []string{"antigravity-cli", "antigravity", "antigravity-ide"}
	roots := make([]AntigravityRoot, 0, len(rootNames))

	for rank, name := range rootNames {
		dir := filepath.Join(geminiHome, name)
		roots = append(
			roots,
			AntigravityRoot{
				Name:              name,
				RootDir:           dir,
				ConversationsDir:  filepath.Join(dir, "conversations"),
				BrainDir:          filepath.Join(dir, "brain"),
				AnnotationsDir:    filepath.Join(dir, "annotations"),
				SummariesDBPath:   filepath.Join(dir, "conversation_summaries.db"),
				DeduplicationRank: rank,
			},
		)
	}

	return StoreRoots{
		GeminiHome:       geminiHome,
		AntigravityRoots: roots,
		GeminiCLITmpDir:  filepath.Join(geminiHome, "tmp"),
	}, nil
}

// ResolveProtectedRootsFromEnv returns the Gemini directories that daemon
// hard-reset must never remove.
//
// Daemon hard-reset checks every protected provider root before deleting
// state so user-owned Antigravity and Gemini CLI artifacts stay untouched.
//
//	roots, err := ResolveProtectedRootsFromEnv(ctx)
//	if err != nil {
//		return err
//	}
//	fmt.Println(roots[0]) // /Users/demo/.gemini
func ResolveProtectedRootsFromEnv(ctx context.Context) ([]string, error) {
	roots, err := ResolveStoreRootsFromEnv(ctx)
	if err != nil {
		return nil, err
	}

	return []string{roots.GeminiHome}, nil
}

// DecodeWorkspaceURI converts a file:// URI into a clean local filesystem
// path.
//
// Non-URI absolute paths return cleaned unchanged, while non-file URI schemes
// return an empty string so remote URLs never become workspace paths.
//
//	path := DecodeWorkspaceURI("file:///Users/demo/my%20repo")
//	fmt.Println(path) // /Users/demo/my repo
func DecodeWorkspaceURI(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	if !strings.Contains(trimmed, "://") {
		return filepath.Clean(trimmed)
	}

	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme != "file" {
		return ""
	}

	if parsed.Path == "" {
		return ""
	}

	decoded, err := url.PathUnescape(parsed.Path)
	if err != nil {
		return filepath.Clean(parsed.Path)
	}

	return filepath.Clean(decoded)
}

// ParseWorkspaceURIsJSON decodes a JSON array of workspace URIs from
// conversation_summaries.workspace_uris into clean local paths.
//
// Malformed JSON falls back to decoding the trimmed string as a single URI so
// older rows still yield a usable workspace path.
//
//	roots := ParseWorkspaceURIsJSON(`["file:///tmp/repo"]`)
//	fmt.Println(roots[0]) // /tmp/repo
func ParseWorkspaceURIsJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	var uris []string
	if err := json.Unmarshal([]byte(trimmed), &uris); err != nil {
		single := DecodeWorkspaceURI(trimmed)
		if single == "" {
			return nil
		}

		return []string{single}
	}

	out := make([]string, 0, len(uris))
	for _, rawURI := range uris {
		decoded := DecodeWorkspaceURI(rawURI)
		if decoded != "" {
			out = append(out, decoded)
		}
	}

	return out
}

// StepOutputPath returns the path where Antigravity spills truncated stdout
// for one step index.
//
// Negative step indices or an empty brain directory return an empty string.
//
//	path := StepOutputPath("/brain/conv-1", 12)
//	fmt.Println(path) // /brain/conv-1/.system_generated/steps/12/output.txt
func StepOutputPath(brainDir string, stepIndex int) string {
	if brainDir == "" || stepIndex < 0 {
		return ""
	}

	return filepath.Join(
		brainDir,
		".system_generated",
		"steps",
		strconv.Itoa(stepIndex),
		"output.txt",
	)
}
