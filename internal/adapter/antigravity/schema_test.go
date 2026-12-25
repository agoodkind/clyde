package antigravity

import (
	"encoding/json"
	"testing"
)

func TestConvertJSONSchemaToOpenAPI(t *testing.T) {
	input := json.RawMessage(
		`{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type": "object",
		"additionalProperties": false,
		"properties": {
			"path": {"type": "string", "description": "File path"},
			"limit": {"type": ["integer", "null"]},
			"mode": {"type": "string", "enum": ["fast", "full"]},
			"tags": {"type": "array", "items": {"type": "string"}},
			"opt": {"anyOf": [{"type": "boolean"}, {"type": "null"}]}
		},
		"required": ["path"]
	}`,
	)

	gotRaw := convertJSONSchemaToOpenAPI(input)
	if len(gotRaw) == 0 {
		t.Fatalf("convertJSONSchemaToOpenAPI returned empty output")
	}

	var got openAPISchemaNode
	if err := json.Unmarshal(gotRaw, &got); err != nil {
		t.Fatalf("unmarshal OpenAPI schema: %v", err)
	}

	if got.Type != "OBJECT" {
		t.Fatalf("Type = %q, want OBJECT", got.Type)
	}

	if got.Properties["path"].Type != "STRING" {
		t.Fatalf("path.Type = %q, want STRING", got.Properties["path"].Type)
	}

	if got.Properties["limit"].Type != "INTEGER" || !got.Properties["limit"].Nullable {
		t.Fatalf("limit = %+v, want INTEGER nullable", got.Properties["limit"])
	}

	if got.Properties["tags"].Type != "ARRAY" || got.Properties["tags"].Items.Type != "STRING" {
		t.Fatalf("tags = %+v, want ARRAY of STRING", got.Properties["tags"])
	}

	if got.Properties["opt"].Type != "BOOLEAN" || !got.Properties["opt"].Nullable {
		t.Fatalf("opt = %+v, want BOOLEAN nullable", got.Properties["opt"])
	}
}
