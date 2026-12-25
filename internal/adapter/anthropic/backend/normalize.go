package anthropicbackend

import (
	"encoding/json"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
)

// normalizeContent delegates to the single OpenAI content normalizer.
func normalizeContent(raw json.RawMessage) ([]OpenAIContentPart, adapteropenai.ContentKind) {
	return adapteropenai.NormalizeContent(raw)
}

// flattenContent collapses message content to a single string for system collection.
func flattenContent(raw json.RawMessage) string {
	return adapteropenai.FlattenContent(raw)
}
