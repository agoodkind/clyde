package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
)

const (
	observedRequestsFilename      = "observed-requests.json"
	observedRequestsFormatVersion = 1
	observedRequestsDirMode       = 0o700
	observedRequestsFileMode      = 0o600
	observedRequestsTempPattern   = ".observed-requests-*.tmp"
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

func writeObservedRequests(path string, observed observedRequestMap) error {
	if path == "" {
		return nil
	}

	entries := encodeObservedRequestEntries(observed)
	content, err := json.Marshal(observedRequestsFile{
		Version: observedRequestsFormatVersion,
		Entries: entries,
	})
	if err != nil {
		slog.Warn(
			"conversation.observed_requests.write_failed",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"path",
			path,
			"err",
			err,
		)

		return fmt.Errorf("encode observed requests: %w", err)
	}

	if err := writeAtomicObservedFile(path, content); err != nil {
		return err
	}

	slog.Debug(
		"conversation.observed_requests.written",
		"concern",
		"conversation.index",
		"component",
		"conversation",
		"path",
		path,
		"entries",
		len(entries),
	)

	return nil
}

func writeAtomicObservedFile(path string, content []byte) error {
	logFailure := func(err error) error {
		slog.Warn(
			"conversation.observed_requests.write_failed",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"path",
			path,
			"err",
			err,
		)

		return err
	}

	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, observedRequestsDirMode); err != nil {
		return logFailure(fmt.Errorf("create observed requests directory %s: %w", directory, err))
	}

	temp, err := os.CreateTemp(directory, observedRequestsTempPattern)
	if err != nil {
		return logFailure(fmt.Errorf("create temporary file in %s: %w", directory, err))
	}

	tempPath := temp.Name()
	if _, err := temp.Write(content); err != nil {
		_ = temp.Close()
		_ = os.Remove(tempPath)

		return logFailure(
			fmt.Errorf("write temporary observed requests file %s: %w", tempPath, err),
		)
	}

	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		_ = os.Remove(tempPath)

		return logFailure(fmt.Errorf("sync temporary observed requests file %s: %w", tempPath, err))
	}

	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)

		return logFailure(
			fmt.Errorf("close temporary observed requests file %s: %w", tempPath, err),
		)
	}

	if err := os.Chmod(tempPath, observedRequestsFileMode); err != nil {
		_ = os.Remove(tempPath)

		return logFailure(
			fmt.Errorf("set mode of temporary observed requests file %s: %w", tempPath, err),
		)
	}

	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)

		return logFailure(fmt.Errorf("replace observed requests file %s: %w", path, err))
	}

	return nil
}

func encodeObservedRequestEntries(observed observedRequestMap) []observedRequest {
	entries := make([]observedRequest, 0, len(observed))
	for requestID, conversationIDs := range observed {
		if requestID == "" || len(conversationIDs) == 0 {
			continue
		}

		copied := slices.Clone(conversationIDs)
		sort.Strings(copied)
		entries = append(
			entries,
			observedRequest{
				RequestID:       requestID,
				ConversationIDs: copied,
			},
		)
	}

	sort.Slice(
		entries,
		func(i, j int) bool {
			return entries[i].RequestID < entries[j].RequestID
		},
	)

	return entries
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

func mergeObservedRecords(
	existing observedRequestMap,
	groups ...[]Record,
) (observedRequestMap, bool) {
	updated := existing
	changed := false

	for _, group := range groups {
		for _, record := range group {
			requestID := normalizeRequestID(record.LatestRequestID)
			if requestID == "" || record.ID == "" {
				continue
			}

			if slices.Contains(updated[requestID], record.ID) {
				continue
			}

			if !changed {
				updated = cloneObservedRequests(existing)
				changed = true
			}

			updated = addObservedRequestInPlace(updated, requestID, record.ID)
		}
	}

	return updated, changed
}

func addObservedRequest(
	existing observedRequestMap,
	requestID string,
	conversationID string,
) (observedRequestMap, bool) {
	requestID = normalizeRequestID(requestID)
	if requestID == "" || conversationID == "" {
		return existing, false
	}

	if slices.Contains(existing[requestID], conversationID) {
		return existing, false
	}

	updated := cloneObservedRequests(existing)
	updated = addObservedRequestInPlace(updated, requestID, conversationID)

	return updated, true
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

func (idx *Index) observedRequestsPath() string {
	if idx.retainedPath == "" {
		return ""
	}

	return filepath.Join(filepath.Dir(idx.retainedPath), observedRequestsFilename)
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
	idx.mu.Lock()
	updated, changed := addObservedRequest(idx.observedRequests, requestID, conversationID)
	path := idx.observedRequestsPath()
	if changed {
		idx.observedRequests = updated
	}

	idx.mu.Unlock()

	if !changed || path == "" {
		return
	}

	if err := writeObservedRequests(path, updated); err != nil {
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
