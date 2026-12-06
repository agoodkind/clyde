package geministore

import "testing"

func TestParseAnnotationPBTXT(t *testing.T) {
	t.Parallel()

	raw := []byte(
		`title:"investigate \"clyde\" export"  archived:true  last_user_view_time:{seconds:1796525097  nanos:494000000}`,
	)
	meta := ParseAnnotationPBTXT(raw)
	if meta.Title != `investigate "clyde" export` {
		t.Fatalf("Title = %q, want unescaped title", meta.Title)
	}

	if !meta.Archived {
		t.Fatal("Archived = false, want true")
	}

	onlyTimestamp := ParseAnnotationPBTXT(
		[]byte(`last_user_view_time:{seconds:1796517941  nanos:204000000}`),
	)
	if onlyTimestamp.Title != "" || onlyTimestamp.Archived {
		t.Fatalf("onlyTimestamp = %#v, want zero", onlyTimestamp)
	}
}
