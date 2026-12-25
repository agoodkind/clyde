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
			"path": {"type": "string", "description": "File path", "minLength": 1},
			"limit": {"type": ["integer", "null"], "minimum": 1},
			"mode": {"type": "string", "enum": ["fast", "full"]},
			"tags": {"type": "array", "items": {"type": "string"}, "minItems": 1, "maxItems": 5},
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

	if got.Properties["path"].Type != "STRING" ||
		got.Properties["path"].MinLength == nil ||
		*got.Properties["path"].MinLength != 1 {
		t.Fatalf("path = %+v, want STRING minLength=1", got.Properties["path"])
	}

	if got.Properties["limit"].Type != "INTEGER" ||
		!got.Properties["limit"].Nullable ||
		got.Properties["limit"].Minimum == nil ||
		*got.Properties["limit"].Minimum != 1 {
		t.Fatalf("limit = %+v, want INTEGER nullable minimum=1", got.Properties["limit"])
	}

	if got.Properties["tags"].Type != "ARRAY" ||
		got.Properties["tags"].Items.Type != "STRING" ||
		got.Properties["tags"].MinItems == nil || *got.Properties["tags"].MinItems != 1 ||
		got.Properties["tags"].MaxItems == nil || *got.Properties["tags"].MaxItems != 5 {
		t.Fatalf("tags = %+v, want ARRAY of STRING minItems=1 maxItems=5", got.Properties["tags"])
	}

	if got.Properties["opt"].Type != "BOOLEAN" || !got.Properties["opt"].Nullable {
		t.Fatalf("opt = %+v, want BOOLEAN nullable", got.Properties["opt"])
	}
}
