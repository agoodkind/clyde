package capture

import (
	"context"
	"time"
)

// waitingWrites collects the records and shapes of one save delay. One
// proxied request sends one record and one shape. A separate delay for each
// kind would let the queue of the other kind fill.
type waitingWrites struct {
	records     []queuedRecord
	recordBytes int
	shapes      shapeBatch
}

func newWaitingWrites() waitingWrites {
	return waitingWrites{records: nil, recordBytes: 0, shapes: newShapeBatch()}
}

func (waiting *waitingWrites) addRecord(queued queuedRecord) {
	waiting.records = append(waiting.records, queued)
	waiting.recordBytes += queued.storedBytes()
}

func (waiting *waitingWrites) full(queueDepth int) bool {
	return len(waiting.records) >= queueDepth ||
		waiting.recordBytes >= maximumBatchBytes ||
		waiting.shapes.received >= queueDepth
}

func (s *Store) insertWaitingRecord(ctx context.Context, first queuedRecord) {
	waiting := newWaitingWrites()
	waiting.addRecord(first)
	s.insertWaiting(ctx, waiting)
}

func (s *Store) insertWaitingShape(ctx context.Context, first DriftShape) {
	waiting := newWaitingWrites()
	waiting.shapes.add(first)
	s.insertWaiting(ctx, waiting)
}

// insertWaiting collects the writes of one save delay. One transaction for
// each database then writes each changed page once for all of them.
func (s *Store) insertWaiting(ctx context.Context, waiting waitingWrites) {
	s.collectWaiting(&waiting)

	var batch []queuedRecord

	for _, queued := range waiting.records {
		if hour, changed := s.needsSegment(); changed {
			// The earlier records belong to the file of the previous hour.
			s.insertBatch(ctx, batch)
			batch = nil

			if !s.openNextSegment(ctx, queued.record, hour) {
				continue
			}
		}

		batch = append(batch, queued)
	}

	s.insertBatch(ctx, batch)
	s.insertShapes(ctx, waiting.shapes.shapes)
}

// collectWaiting adds the writes that arrive during the save delay. It stops
// early at the size limits and when the store closes.
func (s *Store) collectWaiting(waiting *waitingWrites) {
	timer := time.NewTimer(s.saveDelay)
	defer timer.Stop()

	delayed := s.saveDelay > 0

	for !waiting.full(s.cfg.QueueDepth) {
		if delayed {
			select {
			case queued := <-s.records:
				waiting.addRecord(queued)
			case shape := <-s.shapes:
				waiting.shapes.add(shape)
			case <-timer.C:
				delayed = false
			case <-s.done:
				delayed = false
			}

			continue
		}

		select {
		case queued := <-s.records:
			waiting.addRecord(queued)
		case shape := <-s.shapes:
			waiting.shapes.add(shape)
		default:
			return
		}
	}
}
