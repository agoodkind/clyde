package anthropicbackend

import (
	"strings"

	"goodkind.io/clyde/internal/adapter/anthropic"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
)

// MergeCollectedEvents applies structured output and refusal handling.
//
// Anthropic can report a refusal in the stop reason without emitting an
// explicit refusal event.
//
// Results:
//   - message: the collected answer with any requested JSON conversion.
func MergeCollectedEvents(
	events []adapterrender.Event,
	coercion anthropic.JSONCoercion,
	anthropicStopReason string,
) adapteropenai.CollectedMessage {
	collected := adapterrender.CollectMessage(events)
	if coercion.Coerce != nil {
		coerced := coercion.Coerce(collected.Text)
		if coercion.Validate == nil || coercion.Validate(coerced) {
			collected.Text = coerced
		}
	}

	if collected.Refusal == "" && strings.EqualFold(anthropicStopReason, "refusal") &&
		strings.TrimSpace(collected.Text) != "" {
		collected.Refusal = collected.Text
	}

	return collected
}
