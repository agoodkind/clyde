package anthropic

import "testing"

func TestThreadTypeForLineage(t *testing.T) {
	t.Parallel()

	if got := ThreadTypeForLineage(""); got != ThreadTypeCreate {
		t.Fatalf("ThreadTypeForLineage(\"\") = %q, want %q", got, ThreadTypeCreate)
	}

	if got := ThreadTypeForLineage("   "); got != ThreadTypeCreate {
		t.Fatalf("ThreadTypeForLineage(spaces) = %q, want %q", got, ThreadTypeCreate)
	}

	if got := ThreadTypeForLineage("msg_01abc"); got != ThreadTypeContinue {
		t.Fatalf("ThreadTypeForLineage(msg_01abc) = %q, want %q", got, ThreadTypeContinue)
	}
}
