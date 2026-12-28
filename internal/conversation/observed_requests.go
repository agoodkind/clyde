package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
)

const (
	// Earlier versions store the complete history in this JSON file. The index
	// imports the file and never changes it.
	observedRequestsFilename      = "observed-requests.json"
	observedRequestsFormatVersion = 1
)

var errUnsupportedObservedRequestsVersion = errors.New(
	"unsupported observed requests format version",
)

type observedRequestsFile struct {
	Version int               `json:"version"`
	Entries []observedRequest `json:"entries"`
}

type observedRequest struct {
	RequestID       string   `json:"request_id"`
	ConversationIDs []string `json:"conversation_ids"`
}

// observedRequestMap maps a normalized provider request id to the sorted,
// deduplicated conversation ids where Clyde has observed that request id.
type observedRequestMap map[string][]string

func readObservedRequests(path string) (observedRequestMap, error) {
	if path == "" {
		return make(observedRequestMap), nil
	}

	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(observedRequestMap), nil
	}

	if err != nil {
		slog.Warn(
			"conversation.observed_requests.read_failed",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("read observed requests file %s: %w", path, err)
	}

	var file observedRequestsFile
	if err := json.Unmarshal(content, &file); err != nil {
		slog.Warn(
			"conversation.observed_requests.decode_failed",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("decode observed requests file %s: %w", path, err)
	}

	if file.Version != observedRequestsFormatVersion {
		err := fmt.Errorf(
			"%w: file %s has version %d; supported version is %d",
			errUnsupportedObservedRequestsVersion,
			path,
			file.Version,
			observedRequestsFormatVersion,
		)
		slog.Warn(
			"conversation.observed_requests.version_rejected",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"path",
			path,
			"err",
			err,
		)

		return nil, err
	}

	observed := make(observedRequestMap, len(file.Entries))
	for _, entry := range file.Entries {
		requestID := normalizeRequestID(entry.RequestID)
		if requestID == "" {
			continue
		}

		for _, conversationID := range entry.ConversationIDs {
			observed = addObservedRequestInPlace(observed, requestID, conversationID)
		}
	}

	return observed, nil
}

func cloneObservedRequests(observed observedRequestMap) observedRequestMap {
	cloned := make(observedRequestMap, len(observed))
	for requestID, conversationIDs := range observed {
		cloned[requestID] = slices.Clone(conversationIDs)
	}

	return cloned
}

func addObservedRequestInPlace(
	observed observedRequestMap,
	requestID string,
	conversationID string,
) observedRequestMap {
	requestID = normalizeRequestID(requestID)
	if requestID == "" || conversationID == "" {
		return observed
	}

	if observed == nil {
		observed = make(observedRequestMap)
	}

	existing := observed[requestID]
	if slices.Contains(existing, conversationID) {
		return observed
	}

	updated := append(slices.Clone(existing), conversationID)
	sort.Strings(updated)
	observed[requestID] = updated

	return observed
}

// mergeObservedRecords returns the history with the current request of each
// record, and the pairs that existing does not contain. It never changes
// existing, because a lookup can read it at the same time.
func mergeObservedRecords(
	existing observedRequestMap,
	groups ...[]Record,
) (observedRequestMap, []observedPair) {
	updated := existing
	var added []observedPair

	for _, group := range groups {
		for _, record := range group {
			requestID := normalizeRequestID(record.LatestRequestID)
			if requestID == "" || record.ID == "" {
				continue
			}

			if slices.Contains(updated[requestID], record.ID) {
				continue
			}

			if len(added) == 0 {
				updated = cloneObservedRequests(existing)
			}

			updated = addObservedRequestInPlace(updated, requestID, record.ID)
			added = append(added, observedPair{requestID: requestID, conversationID: record.ID})
		}
	}

	return updated, added
}

// recordByRequestID matches a provider request id against each record's current
// LatestRequestID and the durable observed request history. Twin records for
// one conversation count once, and distinct conversations increment the count.
func recordByRequestID(
	records []Record,
	observed observedRequestMap,
	requestID string,
) (Record, int) {
	requestID = normalizeRequestID(requestID)
	if requestID == "" {
		return emptyRecord(), 0
	}

	first := emptyRecord()
	carriers := 0
	var seenIDs map[string]bool

	recordCarrier := func(record Record) {
		if carriers == 0 {
			first = record
			carriers = 1

			return
		}

		if record.ID != "" && record.ID == first.ID {
			return
		}

		if record.ID != "" {
			if seenIDs == nil {
				seenIDs = map[string]bool{}
				if first.ID != "" {
					seenIDs[first.ID] = true
				}
			}

			if seenIDs[record.ID] {
				return
			}

			seenIDs[record.ID] = true
		}

		carriers++
	}

	for _, record := range records {
		if normalizeRequestID(record.LatestRequestID) != requestID {
			continue
		}

		recordCarrier(record)
	}

	for _, conversationID := range observed[requestID] {
		if conversationID == "" {
			continue
		}

		record, ok := recordByExactID(records, conversationID)
		if !ok {
			continue
		}

		recordCarrier(record)
	}

	return first, carriers
}

func recordByExactID(records []Record, id string) (Record, bool) {
	for _, record := range records {
		if record.ID == id {
			return record, true
		}
	}

	return emptyRecord(), false
}

func (idx *Index) recordByIndexedRequestID(records []Record, requestID string) (Record, int) {
	idx.mu.Lock()
	observed := idx.observedRequests
	idx.mu.Unlock()

	return recordByRequestID(records, observed, requestID)
}

func (idx *Index) recordObservedRequest(
	ctx context.Context,
	requestID string,
	conversationID string,
) {
	record := emptyRecord()
	record.ID = conversationID
	record.LatestRequestID = requestID
	idx.observeRecords([]Record{record})

	if err := idx.saveObservedRequests(ctx); err != nil {
		slog.WarnContext(
			ctx,
			"conversation.observed_requests.persist_after_resolve_failed",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"request_id",
			requestID,
			"conversation_id",
			conversationID,
			"err",
			err,
		)
	}
}
