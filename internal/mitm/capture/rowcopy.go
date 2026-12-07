package capture

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
)

//go:embed sql/legacy_import_bodies.sql
var legacyImportBodiesSQL string

//go:embed sql/legacy_import_decoded_bodies.sql
var legacyImportDecodedBodiesSQL string

//go:embed sql/legacy_import_insert_request.sql
var legacyImportInsertRequestSQL string

//go:embed sql/legacy_import_insert_body.sql
var legacyImportInsertBodySQL string

//go:embed sql/legacy_import_insert_decoded_body.sql
var legacyImportInsertDecodedBodySQL string

//go:embed sql/legacy_import_insert_tool_event.sql
var legacyImportInsertToolEventSQL string

//go:embed sql/legacy_import_find_request.sql
var legacyImportFindRequestSQL string

type legacyBody struct {
	which       string
	contentType string
	isText      int64
	truncated   int64
	data        []byte
}

type legacyDecodedBody struct {
	id                 int64
	which              string
	format             string
	status             string
	decodeError        string
	representationJSON []byte
}

type legacyToolEvent struct {
	ordering            int64
	orderingText        string
	callID              string
	toolName            string
	inputRepresentation string
	inputEncoding       string
}

func (r *legacyImportRun) importRequest(
	ctx context.Context,
	transaction *sql.Tx,
	request legacyRequest,
) (bool, error) {
	result, err := transaction.ExecContext(
		ctx,
		legacyImportInsertRequestSQL,
		request.timestamp,
		request.client,
		request.provider,
		request.concern,
		request.host,
		request.method,
		request.path,
		request.status,
		request.requestID,
		request.upstreamRequestID,
		request.sessionID,
		request.conversationID,
		request.conversationSource,
		request.traceID,
		request.requestHeaders,
		request.responseHeaders,
		request.requestType,
		request.responseType,
		request.requestBytes,
		request.responseBytes,
		request.durationMS,
		request.id,
	)
	if err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_request_failed",
			"legacy_request_id",
			request.id,
			"path",
			r.targetPath,
			"err",
			err,
		)

		return false, fmt.Errorf("capture: write legacy request %d: %w", request.id, err)
	}

	insertedRows, err := result.RowsAffected()
	if err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_request_failed",
			"legacy_request_id",
			request.id,
			"path",
			r.targetPath,
			"err",
			err,
		)

		return false, fmt.Errorf("capture: count rows for legacy request %d: %w", request.id, err)
	}

	if insertedRows == 0 {
		return r.requestPresent(ctx, transaction, request.id)
	}

	rowID, err := result.LastInsertId()
	if err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_request_failed",
			"legacy_request_id",
			request.id,
			"path",
			r.targetPath,
			"err",
			err,
		)

		return false, fmt.Errorf("capture: read row id for legacy request %d: %w", request.id, err)
	}

	if err := r.copyBodies(ctx, transaction, request.id, rowID); err != nil {
		return false, err
	}

	if !r.tables.hasDecodedBodies {
		return true, nil
	}

	if err := r.copyDecodedBodies(ctx, transaction, request.id, rowID); err != nil {
		return false, err
	}

	return true, nil
}

func (r *legacyImportRun) requestPresent(
	ctx context.Context,
	transaction *sql.Tx,
	legacyID int64,
) (bool, error) {
	var count int64
	if err := transaction.QueryRowContext(ctx, legacyImportFindRequestSQL, legacyID).Scan(
		&count,
	); err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_request_failed",
			"legacy_request_id",
			legacyID,
			"path",
			r.targetPath,
			"err",
			err,
		)

		return false, fmt.Errorf("capture: find imported legacy request %d: %w", legacyID, err)
	}

	return count == 1, nil
}

func (r *legacyImportRun) copyBodies(
	ctx context.Context,
	transaction *sql.Tx,
	legacyID int64,
	rowID int64,
) error {
	bodies, err := r.readBodies(ctx, legacyID)
	if err != nil {
		return err
	}

	for _, body := range bodies {
		if _, err := transaction.ExecContext(
			ctx,
			legacyImportInsertBodySQL,
			rowID,
			body.which,
			body.contentType,
			body.isText,
			body.truncated,
			body.data,
		); err != nil {
			r.store.log.WarnContext(
				ctx,
				"mitm.capture.legacy_import_request_failed",
				"legacy_request_id",
				legacyID,
				"path",
				r.targetPath,
				"err",
				err,
			)

			return fmt.Errorf("capture: write legacy request %d body: %w", legacyID, err)
		}
	}

	return nil
}

func (r *legacyImportRun) readBodies(ctx context.Context, legacyID int64) ([]legacyBody, error) {
	rows, err := r.legacy.QueryContext(ctx, legacyImportBodiesSQL, legacyID)
	if err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_request_failed",
			"legacy_request_id",
			legacyID,
			"path",
			r.targetPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("capture: read legacy request %d bodies: %w", legacyID, err)
	}

	defer func() { _ = rows.Close() }()
	var bodies []legacyBody

	for rows.Next() {
		var body legacyBody
		if err := rows.Scan(
			&body.which,
			&body.contentType,
			&body.isText,
			&body.truncated,
			&body.data,
		); err != nil {
			r.store.log.WarnContext(
				ctx,
				"mitm.capture.legacy_import_request_failed",
				"legacy_request_id",
				legacyID,
				"path",
				r.targetPath,
				"err",
				err,
			)

			return nil, fmt.Errorf("capture: scan legacy request %d body: %w", legacyID, err)
		}

		bodies = append(bodies, body)
	}

	if err := rows.Err(); err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_request_failed",
			"legacy_request_id",
			legacyID,
			"path",
			r.targetPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("capture: read legacy request %d bodies: %w", legacyID, err)
	}

	return bodies, nil
}

func (r *legacyImportRun) copyDecodedBodies(
	ctx context.Context,
	transaction *sql.Tx,
	legacyID int64,
	rowID int64,
) error {
	decodedBodies, err := r.readDecodedBodies(ctx, legacyID)
	if err != nil {
		return err
	}

	for _, decoded := range decodedBodies {
		result, err := transaction.ExecContext(
			ctx,
			legacyImportInsertDecodedBodySQL,
			rowID,
			decoded.which,
			decoded.format,
			decoded.status,
			decoded.decodeError,
			decoded.representationJSON,
		)
		if err != nil {
			r.store.log.WarnContext(
				ctx,
				"mitm.capture.legacy_import_request_failed",
				"legacy_request_id",
				legacyID,
				"path",
				r.targetPath,
				"err",
				err,
			)

			return fmt.Errorf("capture: write legacy request %d decoded body: %w", legacyID, err)
		}

		decodedID, err := result.LastInsertId()
		if err != nil {
			r.store.log.WarnContext(
				ctx,
				"mitm.capture.legacy_import_request_failed",
				"legacy_request_id",
				legacyID,
				"path",
				r.targetPath,
				"err",
				err,
			)

			return fmt.Errorf("capture: read legacy request %d decoded body id: %w", legacyID, err)
		}

		if !r.tables.hasToolEvents {
			continue
		}

		if err := r.copyToolEvents(ctx, transaction, legacyID, decoded.id, decodedID); err != nil {
			return err
		}
	}

	return nil
}

func (r *legacyImportRun) readDecodedBodies(
	ctx context.Context,
	legacyID int64,
) ([]legacyDecodedBody, error) {
	rows, err := r.legacy.QueryContext(ctx, legacyImportDecodedBodiesSQL, legacyID)
	if err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_request_failed",
			"legacy_request_id",
			legacyID,
			"path",
			r.targetPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("capture: read legacy request %d decoded bodies: %w", legacyID, err)
	}

	defer func() { _ = rows.Close() }()
	var decodedBodies []legacyDecodedBody

	for rows.Next() {
		var decoded legacyDecodedBody
		if err := rows.Scan(
			&decoded.id,
			&decoded.which,
			&decoded.format,
			&decoded.status,
			&decoded.decodeError,
			&decoded.representationJSON,
		); err != nil {
			r.store.log.WarnContext(
				ctx,
				"mitm.capture.legacy_import_request_failed",
				"legacy_request_id",
				legacyID,
				"path",
				r.targetPath,
				"err",
				err,
			)

			return nil, fmt.Errorf(
				"capture: scan legacy request %d decoded body: %w",
				legacyID,
				err,
			)
		}

		decodedBodies = append(decodedBodies, decoded)
	}

	if err := rows.Err(); err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_request_failed",
			"legacy_request_id",
			legacyID,
			"path",
			r.targetPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("capture: read legacy request %d decoded bodies: %w", legacyID, err)
	}

	return decodedBodies, nil
}

func (r *legacyImportRun) copyToolEvents(
	ctx context.Context,
	transaction *sql.Tx,
	legacyID int64,
	legacyDecodedID int64,
	decodedID int64,
) error {
	events, err := r.readToolEvents(ctx, legacyID, legacyDecodedID)
	if err != nil {
		return err
	}

	for _, event := range events {
		if _, err := transaction.ExecContext(
			ctx,
			legacyImportInsertToolEventSQL,
			decodedID,
			event.ordering,
			event.orderingText,
			event.callID,
			event.toolName,
			event.inputRepresentation,
			event.inputEncoding,
		); err != nil {
			r.store.log.WarnContext(
				ctx,
				"mitm.capture.legacy_import_request_failed",
				"legacy_request_id",
				legacyID,
				"path",
				r.targetPath,
				"err",
				err,
			)

			return fmt.Errorf("capture: write legacy request %d tool event: %w", legacyID, err)
		}
	}

	return nil
}

func (r *legacyImportRun) readToolEvents(
	ctx context.Context,
	legacyID int64,
	legacyDecodedID int64,
) ([]legacyToolEvent, error) {
	rows, err := r.legacy.QueryContext(ctx, r.tables.toolEventsQuery, legacyDecodedID)
	if err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_request_failed",
			"legacy_request_id",
			legacyID,
			"path",
			r.targetPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("capture: read legacy request %d tool events: %w", legacyID, err)
	}

	defer func() { _ = rows.Close() }()
	var events []legacyToolEvent

	for rows.Next() {
		var event legacyToolEvent
		if err := rows.Scan(
			&event.ordering,
			&event.orderingText,
			&event.callID,
			&event.toolName,
			&event.inputRepresentation,
			&event.inputEncoding,
		); err != nil {
			r.store.log.WarnContext(
				ctx,
				"mitm.capture.legacy_import_request_failed",
				"legacy_request_id",
				legacyID,
				"path",
				r.targetPath,
				"err",
				err,
			)

			return nil, fmt.Errorf("capture: scan legacy request %d tool event: %w", legacyID, err)
		}

		events = append(events, event)
	}

	if err := rows.Err(); err != nil {
		r.store.log.WarnContext(
			ctx,
			"mitm.capture.legacy_import_request_failed",
			"legacy_request_id",
			legacyID,
			"path",
			r.targetPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("capture: read legacy request %d tool events: %w", legacyID, err)
	}

	return events, nil
}
