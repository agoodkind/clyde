//go:build live

package live

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

type responsesCapture struct {
	client          string
	path            string
	status          int
	responseHeaders string
	requestBody     string
	responseBody    string
}

func (h *harness) waitForResponsesCaptures(t *testing.T, probeID string, timeout time.Duration) []responsesCapture {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		captures, err := readResponsesCaptures(h.stateRoot, probeID)
		if err == nil && validateResponsesCaptureBoundaries(captures) == nil {
			return captures
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("capture store did not record ingress and passthrough rows for %q within %s", probeID, timeout)
	return nil
}

func validateResponsesCaptureBoundaries(captures []responsesCapture) error {
	counts := map[string]int{
		"adapter.ingress":     0,
		"adapter.passthrough": 0,
	}
	for _, capture := range captures {
		if _, ok := counts[capture.client]; !ok {
			return fmt.Errorf("unexpected capture client %q", capture.client)
		}
		counts[capture.client]++
		if capture.requestBody == "" {
			return fmt.Errorf("capture client %q has no request body", capture.client)
		}
		if capture.responseBody == "" {
			return fmt.Errorf("capture client %q has no response body", capture.client)
		}
		if capture.responseHeaders == "" {
			return fmt.Errorf("capture client %q has no response headers", capture.client)
		}
	}
	if counts["adapter.ingress"] != 1 || counts["adapter.passthrough"] != 1 {
		return fmt.Errorf("capture counts ingress=%d passthrough=%d, want one each", counts["adapter.ingress"], counts["adapter.passthrough"])
	}
	return nil
}

func captureFileMissing(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

func readResponsesCaptures(stateRoot string, probeID string) ([]responsesCapture, error) {
	captures := make([]responsesCapture, 0, 2)
	for _, path := range captureSegmentPaths(stateRoot) {
		fileCaptures, err := readResponsesCaptureFile(path, probeID)
		if err != nil {
			if captureFileMissing(path) {
				continue
			}
			return nil, err
		}
		captures = append(captures, fileCaptures...)
	}
	return captures, nil
}

func readResponsesCaptureFile(databasePath string, probeID string) ([]responsesCapture, error) {
	database, err := sql.Open("sqlite3", "file:"+databasePath+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open capture database: %w", err)
	}
	defer func() { _ = database.Close() }()
	pattern := "%" + probeID + "%"
	rows, err := database.Query(`SELECT r.client, r.path, r.status, r.resp_headers,
COALESCE(CAST(request_body.data AS TEXT), ''), COALESCE(CAST(response_body.data AS TEXT), '')
FROM requests r
LEFT JOIN bodies request_body ON request_body.request_row_id = r.id AND request_body.which = 'request'
LEFT JOIN bodies response_body ON response_body.request_row_id = r.id AND response_body.which = 'response'
WHERE r.client IN ('adapter.ingress', 'adapter.passthrough')
AND (CAST(request_body.data AS TEXT) LIKE ? OR CAST(response_body.data AS TEXT) LIKE ?)
ORDER BY r.id`, pattern, pattern)
	if err != nil {
		return nil, fmt.Errorf("query capture database: %w", err)
	}
	defer func() { _ = rows.Close() }()
	captures := make([]responsesCapture, 0, 2)
	for rows.Next() {
		var capture responsesCapture
		if err := rows.Scan(&capture.client, &capture.path, &capture.status, &capture.responseHeaders, &capture.requestBody, &capture.responseBody); err != nil {
			return nil, fmt.Errorf("scan capture database: %w", err)
		}
		captures = append(captures, capture)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read capture database: %w", err)
	}
	return captures, nil
}
