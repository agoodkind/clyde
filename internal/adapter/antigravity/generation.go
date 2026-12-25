package antigravity

import (
	"cmp"
	"encoding/json"

	"goodkind.io/clyde/internal/adapter/resolver"
)

type toolChoiceMode string

const (
	toolChoiceAuto           toolChoiceMode = "auto"
	toolChoiceRequired       toolChoiceMode = "required"
	toolChoiceNone           toolChoiceMode = "none"
	callingModeAny                          = "ANY"
	customToolChoiceType                    = "custom"
	toolSearchToolChoiceType                = "tool_search"
)

type responseFormat string

const (
	responseFormatSchema responseFormat = "json_schema"
	responseFormatObject responseFormat = "json_object"
	responseFormatText   responseFormat = "text"
)

func mapChoice(raw json.RawMessage) (*toolConfig, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}

	var value toolChoiceMode
	var selection callingConfig
	if json.Unmarshal(raw, &value) == nil {
		switch value {
		case toolChoiceAuto:
			return nil, nil
		case toolChoiceRequired:
			selection.Mode = callingModeAny
		case toolChoiceNone:
			selection.Mode = "NONE"
		default:
			return nil, invalid("unsupported tool_choice mode")
		}
	} else {
		var named struct {
			Type     string `json:"type"`
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if json.Unmarshal(raw, &named) != nil {
			return nil, invalid("tool_choice requires a named function")
		}

		var toolName string
		switch named.Type {
		case functionToolType:
			toolName = cmp.Or(named.Function.Name, named.Name)
		case customToolChoiceType:
			toolName = named.Name
		case toolSearchToolChoiceType:
			toolName = toolSearchToolChoiceType
		default:
			return nil, invalid("tool_choice requires a named function")
		}

		if toolName == "" {
			return nil, invalid("tool_choice requires a named function")
		}

		selection = callingConfig{Mode: callingModeAny, Names: []string{toolName}}
	}

	return &toolConfig{Calling: selection}, nil
}

func mapGeneration(request resolver.ResolvedRequest, includeThoughts bool) (generationConfig, error) {
	input := request.OpenAI
	maxTokens := cmp.Or(input.MaxOutputTokens, input.MaxComplTokens, input.MaxTokens)
	if maxTokens == nil && request.MaxOutputTokens > 0 {
		maxTokens = &request.MaxOutputTokens
	}

	if request.HasEffortOutputLimit && (maxTokens == nil || *maxTokens > request.MaxOutputTokens) {
		maxTokens = &request.MaxOutputTokens
	}

	options := generationConfig{
		Temperature:     input.Temperature,
		TopP:            input.TopP,
		MaxOutputTokens: maxTokens,
	}
	if len(input.Stop) > 0 && string(input.Stop) != "null" {
		var single string
		if json.Unmarshal(input.Stop, &single) == nil {
			options.StopSequences = []string{single}
		} else if json.Unmarshal(input.Stop, &options.StopSequences) != nil {
			return generationConfig{}, invalid("stop requires a string or list of strings")
		}
	}
	var format struct {
		Type       responseFormat `json:"type"`
		JSONSchema struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if len(input.ResponseFormat) > 0 && string(input.ResponseFormat) != "null" {
		if json.Unmarshal(input.ResponseFormat, &format) != nil {
			return generationConfig{}, invalid("invalid response_format")
		}
		switch format.Type {
		case responseFormatSchema:
			if len(format.JSONSchema.Schema) == 0 {
				return generationConfig{}, invalid("json_schema requires a schema")
			}
			options.ResponseMIMEType = "application/json"
			options.ResponseSchema = format.JSONSchema.Schema
		case responseFormatObject:
			options.ResponseMIMEType = "application/json"
		case responseFormatText:
		default:
			return generationConfig{}, invalid("unsupported response_format type")
		}
	}
	if request.ThinkingLevel != "" || request.ThinkingBudgetTokens > 0 || includeThoughts {
		options.Thinking = &thinkingConfig{
			Level:           thinkingLevelValue(request.ThinkingLevel),
			Budget:          request.ThinkingBudgetTokens,
			IncludeThoughts: includeThoughts,
		}
	}
	return options, nil
}
