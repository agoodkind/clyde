package cursor

import (
	"encoding/json"
	"fmt"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
)

// ChatRequestUnmarshaller decodes a Cursor Chat Completions request.
//
// A string in the reasoning field supplies the reasoning effort.
// The request below sets Reasoning.Effort to "high".
//
//	{"reasoning":"high"}
func (*Ingress) ChatRequestUnmarshaller(request *adapteropenai.ChatRequest) json.Unmarshaler {
	return &chatRequestUnmarshaller{request: request}
}

type chatRequestUnmarshaller struct {
	request *adapteropenai.ChatRequest
}

func (decoder *chatRequestUnmarshaller) UnmarshalJSON(body []byte) error {
	wire := struct {
		*adapteropenai.ChatRequest

		Reasoning *chatReasoning `json:"reasoning"`
	}{
		ChatRequest: decoder.request,
		Reasoning:   nil,
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return fmt.Errorf("decode Cursor chat request: %w", err)
	}

	decoder.request.Reasoning = (*adapteropenai.Reasoning)(wire.Reasoning)

	return nil
}

type chatReasoning adapteropenai.Reasoning

func (reasoning *chatReasoning) UnmarshalJSON(body []byte) error {
	if len(body) > 0 && body[0] == '"' {
		if err := json.Unmarshal(body, &reasoning.Effort); err != nil {
			return fmt.Errorf("decode reasoning effort: %w", err)
		}

		return nil
	}

	if err := json.Unmarshal(body, (*adapteropenai.Reasoning)(reasoning)); err != nil {
		return fmt.Errorf("decode reasoning object: %w", err)
	}

	return nil
}
