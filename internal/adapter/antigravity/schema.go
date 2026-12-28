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

type openAPISchemaType string

const (
	openAPITypeObject  openAPISchemaType = "OBJECT"
	openAPITypeArray   openAPISchemaType = "ARRAY"
	openAPITypeString  openAPISchemaType = "STRING"
	openAPITypeInteger openAPISchemaType = "INTEGER"
	openAPITypeNumber  openAPISchemaType = "NUMBER"
	openAPITypeBoolean openAPISchemaType = "BOOLEAN"
)

type openAPISchemaNode struct {
	Type        openAPISchemaType             `json:"type,omitempty"`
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

	types, nullable := parseSchemaTypes(src.Type)

	var parsedProps map[string]*openAPISchemaNode
	if len(src.Properties) > 0 {
		parsedProps = make(map[string]*openAPISchemaNode, len(src.Properties))
		for name, propRaw := range src.Properties {
			if converted := parseOpenAPISchemaNode(propRaw); converted != nil {
				parsedProps[name] = converted
			}
		}
	}

	parsedItems := parseOpenAPISchemaItems(src.Items)
	variants := src.AnyOf
	if len(variants) == 0 {
		variants = src.OneOf
	}

	if len(types) > 1 {
		branches := make([]*openAPISchemaNode, 0, len(types))
		for _, branchType := range types {
			branches = append(
				branches,
				buildTypedSchemaBranch(branchType, src, parsedProps, parsedItems),
			)
		}

		var out openAPISchemaNode
		out.Title = src.Title
		out.Description = src.Description
		out.Nullable = src.Nullable || nullable
		out.AnyOf = branches
		if len(variants) > 0 {
			applySchemaVariants(&out, variants)
		}

		return &out
	}

	var nodeType openAPISchemaType
	if len(types) == 1 {
		nodeType = types[0]
	}

	out := &openAPISchemaNode{
		Type:        nodeType,
		Format:      src.Format,
		Title:       src.Title,
		Description: src.Description,
		Nullable:    src.Nullable || nullable,
		Enum:        parseSchemaStringEnum(src.Enum),
		Properties:  parsedProps,
		Required:    copyStringSlice(src.Required),
		Items:       parsedItems,
		AnyOf:       nil,
		MinItems:    src.MinItems,
		MaxItems:    src.MaxItems,
		MinLength:   src.MinLength,
		MaxLength:   src.MaxLength,
		Minimum:     src.Minimum,
		Maximum:     src.Maximum,
	}

	if len(variants) > 0 {
		applySchemaVariants(out, variants)
	}

	if out.Type == "" && len(out.Properties) > 0 {
		out.Type = openAPITypeObject
	}

	if out.Type == "" && out.Items != nil {
		out.Type = openAPITypeArray
	}

	sanitizeOpenAPISchemaNode(out)

	return out
}

func buildTypedSchemaBranch(
	branchType openAPISchemaType,
	src jsonSchemaNode,
	props map[string]*openAPISchemaNode,
	items *openAPISchemaNode,
) *openAPISchemaNode {
	var branch openAPISchemaNode
	branch.Type = branchType

	switch branchType {
	case openAPITypeObject:
		branch.Properties = props
		branch.Required = filterSchemaRequired(src.Required, props)
	case openAPITypeArray:
		branch.Items = ensureArrayItems(items)
		branch.MinItems = src.MinItems
		branch.MaxItems = src.MaxItems
	case openAPITypeString:
		branch.Format = src.Format
		branch.Enum = parseSchemaStringEnum(src.Enum)
		branch.MinLength = src.MinLength
		branch.MaxLength = src.MaxLength
	case openAPITypeInteger, openAPITypeNumber:
		branch.Format = src.Format
		branch.Minimum = src.Minimum
		branch.Maximum = src.Maximum
	case openAPITypeBoolean:
	}

	return &branch
}

func sanitizeOpenAPISchemaNode(node *openAPISchemaNode) {
	if node.Type != openAPITypeArray {
		node.Items = nil
		node.MinItems = nil
		node.MaxItems = nil
	} else {
		node.Items = ensureArrayItems(node.Items)
	}

	if node.Type != openAPITypeObject {
		node.Properties = nil
		node.Required = nil
	} else {
		node.Required = filterSchemaRequired(node.Required, node.Properties)
	}

	if node.Type != openAPITypeString {
		node.Enum = nil
		node.MinLength = nil
		node.MaxLength = nil
	}

	if node.Type != openAPITypeString && node.Type != openAPITypeInteger &&
		node.Type != openAPITypeNumber {
		node.Format = ""
	}

	if node.Type != openAPITypeInteger && node.Type != openAPITypeNumber {
		node.Minimum = nil
		node.Maximum = nil
	}
}

func ensureArrayItems(items *openAPISchemaNode) *openAPISchemaNode {
	if items != nil {
		return items
	}

	var fallback openAPISchemaNode
	fallback.Type = openAPITypeString

	return &fallback
}

func parseOpenAPISchemaItems(raw json.RawMessage) *openAPISchemaNode {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}

	if trimmed[0] == '{' {
		return parseOpenAPISchemaNode(trimmed)
	}

	if trimmed[0] != '[' {
		return nil
	}

	var tuple []json.RawMessage
	if err := json.Unmarshal(trimmed, &tuple); err != nil {
		return nil
	}

	elements := make([]*openAPISchemaNode, 0, len(tuple))
	sawNull := false

	for _, entry := range tuple {
		if isNullSchemaVariant(entry) {
			sawNull = true

			continue
		}

		if converted := parseOpenAPISchemaNode(entry); converted != nil {
			elements = append(elements, converted)
		}
	}

	if len(elements) == 0 {
		return nil
	}

	if len(elements) == 1 {
		elements[0].Nullable = elements[0].Nullable || sawNull

		return elements[0]
	}

	var out openAPISchemaNode
	out.Nullable = sawNull
	out.AnyOf = elements

	return &out
}

func filterSchemaRequired(
	required []string,
	props map[string]*openAPISchemaNode,
) []string {
	if len(required) == 0 || len(props) == 0 {
		return nil
	}

	filtered := make([]string, 0, len(required))
	for _, key := range required {
		if _, ok := props[key]; ok {
			filtered = append(filtered, key)
		}
	}

	if len(filtered) == 0 {
		return nil
	}

	return filtered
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

	if len(nonNull) == 1 && out.Type == "" && len(out.Properties) == 0 && out.Items == nil &&
		len(out.AnyOf) == 0 {
		mergeSingleSchemaVariant(out, nonNull[0])

		return
	}

	if len(nonNull) > 0 {
		out.AnyOf = append(out.AnyOf, nonNull...)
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

func parseSchemaTypes(raw json.RawMessage) ([]openAPISchemaType, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}

	var single string
	if err := json.Unmarshal(trimmed, &single); err == nil {
		if strings.EqualFold(strings.TrimSpace(single), "null") {
			return nil, true
		}

		mapped := mapOpenAPIType(single)
		if mapped == "" {
			return nil, false
		}

		return []openAPISchemaType{mapped}, false
	}

	var multi []string
	if err := json.Unmarshal(trimmed, &multi); err != nil {
		return nil, false
	}

	nullable := false
	resolved := make([]openAPISchemaType, 0, len(multi))
	seen := make(map[openAPISchemaType]bool, len(multi))

	for _, item := range multi {
		if strings.EqualFold(strings.TrimSpace(item), "null") {
			nullable = true

			continue
		}

		mapped := mapOpenAPIType(item)
		if mapped != "" && !seen[mapped] {
			seen[mapped] = true
			resolved = append(resolved, mapped)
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

func mapOpenAPIType(raw string) openAPISchemaType {
	switch jsonSchemaType(strings.ToLower(strings.TrimSpace(raw))) {
	case jsonSchemaTypeObject:
		return openAPITypeObject
	case jsonSchemaTypeString:
		return openAPITypeString
	case jsonSchemaTypeInteger:
		return openAPITypeInteger
	case jsonSchemaTypeNumber:
		return openAPITypeNumber
	case jsonSchemaTypeBoolean:
		return openAPITypeBoolean
	case jsonSchemaTypeArray:
		return openAPITypeArray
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
