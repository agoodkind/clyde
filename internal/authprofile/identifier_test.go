package authprofile_test

import (
	"errors"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/authprofile"
)

func TestParseProfileIDAndCLIResolution(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{
		"default",
		"work",
		"alt-1",
		"team_2",
		"0profile",
		strings.Repeat("a", 64),
	} {
		parsed, err := authprofile.ParseProfileID(valid)
		if err != nil {
			t.Fatalf("ParseProfileID(%q) error = %v", valid, err)
		}

		if parsed.String() != valid || !parsed.Valid() {
			t.Fatalf("ParseProfileID(%q) = %q (valid=%v)", valid, parsed, parsed.Valid())
		}
	}

	for _, invalid := range []string{
		"",
		" ",
		"Work",
		"-leading",
		"_leading",
		"../escape",
		"a/b",
		"a.b",
		"with space",
		strings.Repeat("a", 65),
	} {
		_, err := authprofile.ParseProfileID(invalid)
		if !errors.Is(err, authprofile.ErrInvalidProfileID) {
			t.Fatalf("ParseProfileID(%q) error = %v, want ErrInvalidProfileID", invalid, err)
		}
	}

	resolvedDefault, err := authprofile.ResolveCLIProfileID("   ")
	if err != nil {
		t.Fatalf("ResolveCLIProfileID blank error = %v", err)
	}

	if resolvedDefault != authprofile.DefaultProfile {
		t.Fatalf(
			"ResolveCLIProfileID blank = %q, want %q",
			resolvedDefault,
			authprofile.DefaultProfile,
		)
	}

	resolvedNamed, err := authprofile.ResolveCLIProfileID(" work ")
	if err != nil {
		t.Fatalf("ResolveCLIProfileID work error = %v", err)
	}

	if resolvedNamed != authprofile.ProfileID("work") {
		t.Fatalf("ResolveCLIProfileID work = %q, want work", resolvedNamed)
	}
}

func TestParseProviderKey(t *testing.T) {
	t.Parallel()

	key, err := authprofile.ParseProviderKey("antigravity")
	if err != nil {
		t.Fatalf("ParseProviderKey(antigravity) error = %v", err)
	}

	if !key.Valid() || key.String() != "antigravity" {
		t.Fatalf("key = %q (valid=%v)", key, key.Valid())
	}

	for _, invalid := range []string{"", "Anthropic", "a/b", ".."} {
		_, err := authprofile.ParseProviderKey(invalid)
		if !errors.Is(err, authprofile.ErrInvalidProviderKey) {
			t.Fatalf("ParseProviderKey(%q) error = %v, want ErrInvalidProviderKey", invalid, err)
		}
	}
}
