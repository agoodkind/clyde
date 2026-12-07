package capture

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"time"
)

const (
	evidenceIngressClient  = "adapter.ingress"
	evidenceUpstreamClient = "adapter.codex"
	evidenceResponsesPath  = "/v1/responses"
)

//go:embed sql/evidence_exchanges.sql
var evidenceExchangesSQL string

// ExchangeEvidence stores the complete client request, client response, and
// upstream response bodies from one adapter exchange.
type ExchangeEvidence struct {
	RequestID        string
	ClientRequest    []byte
	ClientResponse   []byte
	UpstreamResponse []byte
}

// ExchangeEvidenceQuery selects successful adapter Responses exchanges in a
// time range when their client responses contain MessageID.
type ExchangeEvidenceQuery struct {
	Dir       string
	MessageID string
	Start     time.Time
	End       time.Time
	Limit     int
}

// ReadExchangeEvidence opens each hour file that overlaps the query time range
// for reading only, oldest first, and calls visit for each exchange with
// complete bodies. It skips a missing hour file and stops iteration when visit
// returns false or after Limit exchanges.
func ReadExchangeEvidence(
	ctx context.Context,
	query ExchangeEvidenceQuery,
	visit func(ExchangeEvidence) bool,
) error {
	files, err := listHourFiles(query.Dir, slog.Default())
	if err != nil {
		return err
	}

	paths := make([]string, 0, len(files))
	for _, file := range files {
		if file.Hour.After(query.End) || !file.Hour.Add(time.Hour).After(query.Start) {
			continue
		}

		paths = append(paths, file.Path)
	}

	return readEvidenceFiles(ctx, paths, query, visit)
}

func readEvidenceFiles(
	ctx context.Context,
	paths []string,
	query ExchangeEvidenceQuery,
	visit func(ExchangeEvidence) bool,
) error {
	remaining := query.Limit

	for _, path := range paths {
		if remaining <= 0 {
			return nil
		}

		visited, stopped, err := readEvidenceFile(ctx, path, query, remaining, visit)
		if err != nil {
			return err
		}

		if stopped {
			return nil
		}

		remaining -= visited
	}

	return nil
}

func readEvidenceFile(
	ctx context.Context,
	path string,
	query ExchangeEvidenceQuery,
	limit int,
	visit func(ExchangeEvidence) bool,
) (int, bool, error) {
	if evidenceFileMissing(path) {
		return 0, false, nil
	}

	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		slog.Warn("mitm.capture.evidence_open_failed", "path", path, "err", err)

		return 0, false, fmt.Errorf(
			"capture: the evidence reader could not open the evidence database: %w",
			err,
		)
	}

	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(
		ctx,
		evidenceExchangesSQL,
		evidenceUpstreamClient,
		evidenceIngressClient,
		evidenceResponsesPath,
		query.Start.UnixNano(),
		query.End.UnixNano(),
		query.MessageID,
		limit,
	)
	if err != nil {
		if evidenceFileMissing(path) {
			return 0, false, nil
		}

		slog.Warn("mitm.capture.evidence_query_failed", "path", path, "err", err)

		return 0, false, fmt.Errorf(
			"capture: the evidence reader could not query the evidence: %w",
			err,
		)
	}

	defer func() { _ = rows.Close() }()

	visited := 0

	for rows.Next() {
		var evidence ExchangeEvidence
		if err := rows.Scan(
			&evidence.RequestID,
			&evidence.ClientRequest,
			&evidence.ClientResponse,
			&evidence.UpstreamResponse,
		); err != nil {
			slog.Warn("mitm.capture.evidence_scan_failed", "path", path, "err", err)

			return visited, false, fmt.Errorf(
				"capture: the evidence reader could not scan an evidence row: %w",
				err,
			)
		}

		visited++
		if !visit(evidence) {
			return visited, true, nil
		}
	}

	if err := rows.Err(); err != nil {
		slog.Warn("mitm.capture.evidence_read_failed", "path", path, "err", err)

		return visited, false, fmt.Errorf(
			"capture: the evidence reader could not read the evidence: %w",
			err,
		)
	}

	return visited, false, nil
}

func evidenceFileMissing(path string) bool {
	_, err := os.Stat(path)
	if err == nil {
		return false
	}

	if !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("mitm.capture.evidence_stat_failed", "path", path, "err", err)

		return false
	}

	slog.Debug("mitm.capture.evidence_file_missing", "path", path)

	return true
}
