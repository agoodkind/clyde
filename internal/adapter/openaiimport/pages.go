package openaiimport

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"strconv"
)

// Preserve every original input item, including nested tool and file fields.
type inputPage struct {
	Object  string          `json:"object"`
	Data    json.RawMessage `json:"data"`
	FirstID string          `json:"first_id"`
	LastID  string          `json:"last_id"`
	HasMore *bool           `json:"has_more"`
}

type itemHeader struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

type itemBounds struct {
	first string
	last  string
	count int
}

// The enclosing response decoder already validated the JSON syntax.
// Decode one item at a time to bound allocations on oversized arrays.
func inspectItems(data json.RawMessage, limit int) (itemBounds, error) {
	var bounds itemBounds
	if len(data) == 0 || data[0] != '[' {
		return bounds, ErrInvalidResponse
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	if _, err := decoder.Token(); err != nil {
		return bounds, ErrInvalidResponse
	}

	for decoder.More() {
		if bounds.count == limit {
			return bounds, ErrLimit
		}

		var item itemHeader
		if decoder.Decode(&item) != nil || item.Type == "" {
			return bounds, ErrInvalidResponse
		}

		if bounds.count == 0 {
			bounds.first = item.ID
		}

		bounds.count++
		bounds.last = item.ID
	}

	return bounds, nil
}

func (client *Client) inputs(
	ctx context.Context,
	remoteID string,
	remaining *int64,
) (json.RawMessage, error) {
	query := url.Values{"limit": {strconv.Itoa(pageSize)}, "order": {"asc"}}
	seen := make(map[string]bool)
	var inputs bytes.Buffer
	inputs.WriteByte('[')

	for index := range maxPages {
		data, err := client.fetch(ctx, remoteID+"/input_items", query, remaining)
		if err != nil {
			return nil, err
		}

		var page inputPage
		if json.Unmarshal(data, &page) != nil || page.Object != "list" || page.HasMore == nil {
			return nil, ErrInvalidResponse
		}

		bounds, err := inspectItems(page.Data, pageSize)
		if err != nil {
			return nil, err
		}

		if page.FirstID != bounds.first || page.LastID != bounds.last ||
			seen[page.LastID] || seen[page.FirstID] ||
			(bounds.count == 0 && (index > 0 || *page.HasMore)) {
			return nil, ErrInvalidResponse
		}

		if index > 0 {
			inputs.WriteByte(',')
		}

		inputs.Write(page.Data[1 : len(page.Data)-1])
		if !*page.HasMore {
			inputs.WriteByte(']')

			return inputs.Bytes(), nil
		}

		if page.LastID == "" || len(page.LastID) > 255 {
			return nil, ErrInvalidResponse
		}

		seen[page.LastID] = true
		query.Set("after", page.LastID)
	}

	return nil, ErrLimit
}
