package openaiimport

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
)

const maxResponseTurns = 32

type responseOutput struct {
	Output []json.RawMessage `json:"output"`
}

// RetrieveHistory retrieves a response and the turns linked to it.
//
// A single deadline and byte budget cover the chain. The input includes
// earlier response outputs in order. An item shared by two turns appears
// once when OpenAI supplies the same item ID.
//
// Results:
//   - response: the requested response with its earlier input history.
//   - error: unavailable, invalid, or oversized history.
func (client *Client) RetrieveHistory(ctx context.Context, remoteID string) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	turns, err := client.responseTurns(ctx, remoteID)
	if err != nil {
		return Response{}, err
	}

	latest := turns[0]
	if len(turns) == 1 {
		return latest, nil
	}

	input, err := stitchInputs(turns)
	if err != nil {
		return Response{}, err
	}

	latest.Input = input
	slog.DebugContext(ctx, "adapter.openai.history_imported", "turns", len(turns))

	return latest, nil
}

func (client *Client) responseTurns(ctx context.Context, remoteID string) ([]Response, error) {
	remaining := int64(maxBytes)
	seen := make(map[string]bool)
	var turns []Response

	for {
		if len(turns) == maxResponseTurns {
			return nil, ErrLimit
		}

		if seen[remoteID] {
			return nil, ErrInvalidResponse
		}

		seen[remoteID] = true
		turn, err := client.retrieve(ctx, remoteID, &remaining)
		if err != nil {
			return nil, err
		}

		turns = append(turns, turn)
		if turn.PreviousResponseID == "" {
			return turns, nil
		}

		remoteID = turn.PreviousResponseID
	}
}

func stitchInputs(turns []Response) (json.RawMessage, error) {
	seen := make(map[string]bool)
	items := make([]json.RawMessage, 0)

	for index, turn := range slices.Backward(turns) {
		var input []json.RawMessage
		if json.Unmarshal(turn.Input, &input) != nil {
			return nil, ErrInvalidResponse
		}

		var err error
		items, err = appendUnseenItems(items, input, seen)
		if err != nil {
			return nil, err
		}

		if index == 0 {
			break
		}

		var output responseOutput
		if json.Unmarshal(turn.Output, &output) != nil {
			return nil, ErrInvalidResponse
		}

		items, err = appendUnseenItems(items, output.Output, seen)
		if err != nil {
			return nil, err
		}
	}

	data, err := json.Marshal(items)
	if err != nil {
		return nil, ErrInvalidResponse
	}

	return data, nil
}

func appendUnseenItems(
	destination []json.RawMessage,
	input []json.RawMessage,
	seen map[string]bool,
) ([]json.RawMessage, error) {
	for _, raw := range input {
		var item itemHeader
		if json.Unmarshal(raw, &item) != nil {
			return nil, ErrInvalidResponse
		}

		if item.ID != "" {
			if seen[item.ID] {
				continue
			}

			seen[item.ID] = true
		}

		destination = append(destination, raw)
	}

	return destination, nil
}
