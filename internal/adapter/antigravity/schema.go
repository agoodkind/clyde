package antigravity

import (
	"bytes"
	"encoding/json"
	"strings"
)

type jsonSchemaNode struct {
	Type        json.RawMessage            `json:"type,omitempty"`
	Format      string                     `json:"format,omitempty"`
	Title       string                     `json:"title,omitempty"`
	Description string                     `json:"description,omitempty"`
	Nullable    bool                       `json:"nullable,omitempty"`
	Enum        []json.RawMessage          `json:"enum,omitempty"`
	Properties  map[string]json.RawMessage `json:"properties,omitempty"`
	Required    []string                   `json:"required,omitempty"`
	Items       json.RawMessage            `json:"items,omitempty"`
	AnyOf       []json.RawMessage          `json:"anyOf,omitempty"`
	OneOf       []json.RawMessage          `json:"oneOf,omitempty"`
	MinItems    *int                       `json:"minItems,omitempty"`
	MaxItems    *int                       `json:"maxItems,omitempty"`
	MinLength   *int                       `json:"minLength,omitempty"`
	MaxLength   *int                       `json:"maxLength,omitempty"`
	Minimum     *float64                   `json:"minimum,omitempty"`
	Maximum     *float64                   `json:"maximum,omitempty"`
}

type openAPISchemaNode struct {
	Type        string                        `json:"type,omitempty"`
	Format      string                        `json:"format,omitempty"`
	Title       string                        `json:"title,omitempty"`
	Description string                        `json:"description,omitempty"`
	Nullable    bool                          `json:"nullable,omitempty"`
	Enum        []string                      `json:"enum,omitempty"`
	Properties  map[string]*openAPISchemaNode `json:"properties,omitempty"`
	Required    []string                      `json:"required,omitempty"`
	Items       *openAPISchemaNode            `json:"items,omitempty"`
	AnyOf       []*openAPISchemaNode          `json:"anyOf,omitempty"`
	MinItems    *int                          `json:"minItems,omitempty"`
	MaxItems    *int                          `json:"maxItems,omitempty"`
	MinLength   *int                          `json:"minLength,omitempty"`
	MaxLength   *int                          `json:"maxLength,omitempty"`
	Minimum     *float64                      `json:"minimum,omitempty"`
	Maximum     *float64                      `json:"maximum,omitempty"`
}

// convertJSONSchemaToOpenAPI translates a JSON Schema tool parameter object
// into the Gemini OpenAPI schema shape used by the Antigravity CLI.
func convertJSONSchemaToOpenAPI(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	converted := parseOpenAPISchemaNode(trimmed)
	if converted == nil {
		return nil
	}

	encoded, err := json.Marshal(converted)
	if err != nil {
		return nil
	}

	return encoded
}

func parseOpenAPISchemaNode(raw json.RawMessage) *openAPISchemaNode {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}

	var src jsonSchemaNode
	if err := json.Unmarshal(trimmed, &src); err != nil {
		return nil
	}

	nodeType, nullable := parseSchemaType(src.Type)
	out := &openAPISchemaNode{
		Type:        nodeType,
		Format:      src.Format,
		Title:       src.Title,
		Description: src.Description,
		Nullable:    src.Nullable || nullable,
		Enum:        parseSchemaStringEnum(src.Enum),
		Properties:  nil,
		Required:    copyStringSlice(src.Required),
		Items:       parseOpenAPISchemaNode(src.Items),
		AnyOf:       nil,
		MinItems:    src.MinItems,
		MaxItems:    src.MaxItems,
		MinLength:   src.MinLength,
		MaxLength:   src.MaxLength,
		Minimum:     src.Minimum,
		Maximum:     src.Maximum,
	}

	if len(src.Properties) > 0 {
		out.Properties = make(map[string]*openAPISchemaNode, len(src.Properties))
		for name, propRaw := range src.Properties {
			if converted := parseOpenAPISchemaNode(propRaw); converted != nil {
				out.Properties[name] = converted
			}
		}
	}

	variants := src.AnyOf
	if len(variants) == 0 {
		variants = src.OneOf
	}

	if len(variants) > 0 {
		applySchemaVariants(out, variants)
	}

	if out.Type == "" && len(out.Properties) > 0 {
		out.Type = "OBJECT"
	}

	if out.Type == "" && out.Items != nil {
		out.Type = "ARRAY"
	}

	return out
}

func applySchemaVariants(out *openAPISchemaNode, variants []json.RawMessage) {
	nonNull := make([]*openAPISchemaNode, 0, len(variants))
	sawNull := false

	for _, variantRaw := range variants {
		if isNullSchemaVariant(variantRaw) {
			sawNull = true

			continue
		}

		if converted := parseOpenAPISchemaNode(variantRaw); converted != nil {
			nonNull = append(nonNull, converted)
		}
	}

	if sawNull {
		out.Nullable = true
	}

	if len(nonNull) == 1 && out.Type == "" && len(out.Properties) == 0 && out.Items == nil {
		mergeSingleSchemaVariant(out, nonNull[0])

		return
	}

	if len(nonNull) > 0 {
		out.AnyOf = nonNull
	}
}

func mergeSingleSchemaVariant(out *openAPISchemaNode, single *openAPISchemaNode) {
	out.Type = single.Type
	out.Format = firstNonEmpty(out.Format, single.Format)
	out.Title = firstNonEmpty(out.Title, single.Title)
	out.Description = firstNonEmpty(out.Description, single.Description)
	out.Nullable = out.Nullable || single.Nullable
	if len(out.Enum) == 0 {
		out.Enum = single.Enum
	}

	out.Properties = single.Properties
	if len(out.Required) == 0 {
		out.Required = single.Required
	}

	out.Items = single.Items
	out.AnyOf = single.AnyOf
	out.MinItems = firstNonNilInt(out.MinItems, single.MinItems)
	out.MaxItems = firstNonNilInt(out.MaxItems, single.MaxItems)
	out.MinLength = firstNonNilInt(out.MinLength, single.MinLength)
	out.MaxLength = firstNonNilInt(out.MaxLength, single.MaxLength)
	out.Minimum = firstNonNilFloat(out.Minimum, single.Minimum)
	out.Maximum = firstNonNilFloat(out.Maximum, single.Maximum)
}

func firstNonNilInt(primary *int, fallback *int) *int {
	if primary != nil {
		return primary
	}

	return fallback
}

func firstNonNilFloat(primary *float64, fallback *float64) *float64 {
	if primary != nil {
		return primary
	}

	return fallback
}

func isNullSchemaVariant(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}

	var src jsonSchemaNode
	if err := json.Unmarshal(trimmed, &src); err != nil {
		return false
	}

	var single string
	if err := json.Unmarshal(src.Type, &single); err == nil {
		return strings.EqualFold(strings.TrimSpace(single), "null")
	}

	return false
}

func parseSchemaType(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", false
	}

	var single string
	if err := json.Unmarshal(trimmed, &single); err == nil {
		return mapOpenAPIType(single), strings.EqualFold(strings.TrimSpace(single), "null")
	}

	var multi []string
	if err := json.Unmarshal(trimmed, &multi); err != nil {
		return "", false
	}

	nullable := false
	resolved := ""

	for _, item := range multi {
		if strings.EqualFold(strings.TrimSpace(item), "null") {
			nullable = true

			continue
		}

		if resolved == "" {
			resolved = mapOpenAPIType(item)
		}
	}

	return resolved, nullable
}

type jsonSchemaType string

const (
	jsonSchemaTypeObject  jsonSchemaType = "object"
	jsonSchemaTypeString  jsonSchemaType = "string"
	jsonSchemaTypeInteger jsonSchemaType = "integer"
	jsonSchemaTypeNumber  jsonSchemaType = "number"
	jsonSchemaTypeBoolean jsonSchemaType = "boolean"
	jsonSchemaTypeArray   jsonSchemaType = "array"
)

func mapOpenAPIType(raw string) string {
	switch jsonSchemaType(strings.ToLower(strings.TrimSpace(raw))) {
	case jsonSchemaTypeObject:
		return "OBJECT"
	case jsonSchemaTypeString:
		return "STRING"
	case jsonSchemaTypeInteger:
		return "INTEGER"
	case jsonSchemaTypeNumber:
		return "NUMBER"
	case jsonSchemaTypeBoolean:
		return "BOOLEAN"
	case jsonSchemaTypeArray:
		return "ARRAY"
	default:
		return ""
	}
}

func parseSchemaStringEnum(values []json.RawMessage) []string {
	if len(values) == 0 {
		return nil
	}

	out := make([]string, 0, len(values))
	for _, raw := range values {
		var str string
		if err := json.Unmarshal(raw, &str); err == nil {
			out = append(out, str)
		}
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

func firstNonEmpty(primary string, fallback string) string {
	if primary != "" {
		return primary
	}

	return fallback
}
