package conversation

import (
	"encoding/json"
	"testing"

	"goodkind.io/clyde/internal/transcript"
)

func TestExportCountsOnlyMatchingRolesAcrossSegments(t *testing.T) {
	t.Parallel()
	index, record, _ := newCompactionExportIndex()
	options := ExportOptions{
		Format:     ExportFormatJSON,
		Content:    NewContentKindSet(ContentKindChat),
		Compaction: CompactionExportOptions{FullHistory: true},
		Roles:      []string{"User"},
		LastN:      1,
	}

	body, err := index.Export(record, options)
	if err != nil {
		t.Fatal(err)
	}

	var turns []transcript.ConversationTurn
	if err := json.Unmarshal(body, &turns); err != nil {
		t.Fatal(err)
	}

	if len(turns) != 1 || turns[0].Role != "user" || turns[0].Text != "tail after first" {
		t.Fatalf("expected the user message before the later assistant turns, got %s", body)
	}

	options.Roles = []string{"user", "assistant"}
	options.LastN = 2
	body, err = index.Export(record, options)
	if err != nil {
		t.Fatal(err)
	}

	if err := json.Unmarshal(body, &turns); err != nil {
		t.Fatal(err)
	}

	if len(turns) != 2 || turns[0].Text != "tail after micro" ||
		turns[1].Text != "tail after latest" {
		t.Fatalf("expected the latest two matching messages in order, got %s", body)
	}
}

func TestSplitRolesDropsEmptyEntries(t *testing.T) {
	t.Parallel()

	roles := SplitRoles(" user, ,assistant,")
	if len(roles) != 2 || roles[0] != "user" || roles[1] != "assistant" {
		t.Fatalf("roles = %v, want [user assistant]", roles)
	}

	if SplitRoles("  ") != nil {
		t.Fatal("blank roles input did not return nil")
	}
}
