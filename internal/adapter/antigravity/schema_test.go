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

func TestConvertJSONSchemaToOpenAPIMultiTypeAndFieldSanitization(t *testing.T) {
	t.Parallel()

	input := json.RawMessage(
		`{
		"type": "object",
		"properties": {
			"params": {
				"description": "Values for named or positional placeholders.",
				"type": ["object", "array"],
				"additionalProperties": {"type": ["string", "number", "boolean", "null"]},
				"items": {"type": ["string", "number", "boolean", "null"]}
			},
			"address": {
				"type": ["string", "integer"],
				"minLength": 2,
				"minimum": 0
			},
			"mismatched": {
				"type": "object",
				"items": {"type": "string"},
				"minItems": 1,
				"minLength": 3,
				"minimum": 5,
				"required": ["missing_prop"]
			}
		},
		"required": ["params", "nonexistent"]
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

	if len(got.Required) != 1 || got.Required[0] != "params" {
		t.Fatalf("Required = %v, want [params]", got.Required)
	}

	params := got.Properties["params"]
	if params == nil || params.Type != "" || params.Items != nil || len(params.AnyOf) != 2 {
		t.Fatalf("params = %+v, want anyOf with 2 branches and no top-level type/items", params)
	}

	if params.AnyOf[0].Type != "OBJECT" || params.AnyOf[0].Items != nil {
		t.Fatalf("params.AnyOf[0] = %+v, want OBJECT without items", params.AnyOf[0])
	}

	arrBranch := params.AnyOf[1]
	if arrBranch.Type != "ARRAY" || arrBranch.Items == nil || !arrBranch.Items.Nullable ||
		len(arrBranch.Items.AnyOf) != 3 {
		t.Fatalf("params.AnyOf[1] = %+v, want ARRAY with nullable 3-type anyOf items", arrBranch)
	}

	address := got.Properties["address"]
	if address == nil || address.Type != "" || len(address.AnyOf) != 2 {
		t.Fatalf("address = %+v, want anyOf with 2 branches", address)
	}

	if address.AnyOf[0].Type != openAPITypeString || address.AnyOf[0].MinLength == nil ||
		*address.AnyOf[0].MinLength != 2 || address.AnyOf[0].Minimum != nil {
		t.Fatalf(
			"address.AnyOf[0] = %+v, want STRING minLength=2 without minimum",
			address.AnyOf[0],
		)
	}

	if address.AnyOf[1].Type != openAPITypeInteger || address.AnyOf[1].Minimum == nil ||
		*address.AnyOf[1].Minimum != 0 || address.AnyOf[1].MinLength != nil {
		t.Fatalf(
			"address.AnyOf[1] = %+v, want INTEGER minimum=0 without minLength",
			address.AnyOf[1],
		)
	}

	mismatched := got.Properties["mismatched"]
	if mismatched == nil || mismatched.Type != "OBJECT" || mismatched.Items != nil ||
		mismatched.MinItems != nil || mismatched.MinLength != nil ||
		mismatched.Minimum != nil || len(mismatched.Required) != 0 {
		t.Fatalf("mismatched = %+v, want OBJECT with incompatible fields stripped", mismatched)
	}
}
