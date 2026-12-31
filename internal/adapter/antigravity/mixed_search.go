package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/render"
)

// Gemini can sign a search and leave the parallel client calls unsigned.
// Save the search position and result with the signed call.
type searchExchange struct {
	Index  int  `json:"index"`
	Call   part `json:"call"`
	Result part `json:"result"`
}

func insertSearches(searches []searchExchange, calls, results *content) {
	for _, search := range searches {
		// Serial clients may have received only the first public call.
		calls.Parts = slices.Insert(calls.Parts, min(search.Index, len(calls.Parts)), search.Call)
		results.Parts = slices.Insert(
			results.Parts,
			min(search.Index, len(results.Parts)),
			search.Result,
		)
	}
}

func restoreMixedSearches(messages []openai.ChatMessage, history []content) error {
	var saved map[string]string

	for _, message := range messages {
		if message.SearchHistory != nil {
			continue
		}

		for _, entry := range message.ReplayParts {
			if entry.Origin != render.OriginAntigravity ||
				entry.Kind != render.SyntheticToolSignature ||
				entry.Body == "" {
				continue
			}

			if saved == nil {
				saved = make(map[string]string)
			}

			saved[entry.Ref] = entry.Body
		}
	}

	if len(saved) == 0 {
		return nil
	}

	for i := 1; i < len(history); i++ {
		calls, results := &history[i-1], &history[i]
		if !isToolResponseContent(*results) {
			continue
		}

		for _, item := range calls.Parts {
			if item.FunctionCall == nil {
				continue
			}

			data, ok := saved[item.FunctionCall.ID]
			if !ok {
				continue
			}

			searches, err := unmarshalSearches(data)
			if err != nil {
				return err
			}

			insertSearches(searches, calls, results)

			break
		}
	}

	return nil
}

func (body *GenerateContentRequest) appendSearchHistory(message openai.ChatMessage) error {
	for _, saved := range message.ReplayParts {
		if saved.Origin != render.OriginAntigravity || saved.Ref != message.SearchHistory.ID ||
			saved.Body == "" {
			continue
		}

		searches, err := unmarshalSearches(saved.Body)
		if err != nil {
			return err
		}

		calls := content{Role: roleModel, Parts: nil}
		results := content{Role: roleModel, Parts: nil}
		insertSearches(searches, &calls, &results)
		body.Contents = append(body.Contents, calls, results)
	}

	return nil
}

func reportMissingSearches(ctx context.Context, messages []openai.ChatMessage, history []content) {
	restored := make(map[string]bool)

	for _, item := range history {
		for _, entry := range item.Parts {
			if entry.FunctionResponse != nil {
				restored[entry.FunctionResponse.ID] = true
			}
		}
	}

	for _, message := range messages {
		if search := message.SearchHistory; search != nil && !restored[search.ID] {
			slog.WarnContext(ctx, "adapter.antigravity.search_history_omitted")
		}
	}
}

func unmarshalSearches(data string) ([]searchExchange, error) {
	var searches []searchExchange
	if err := json.Unmarshal([]byte(data), &searches); err != nil {
		slog.Warn("adapter.antigravity.mixed_search_decode_failed", "err", err)

		return nil, fmt.Errorf("decode parallel web searches: %w", err)
	}

	for _, search := range searches {
		if search.Index < 0 || search.Call.FunctionCall == nil ||
			search.Result.FunctionResponse == nil {
			return nil, invalid("invalid stored web search")
		}
	}

	return searches, nil
}
