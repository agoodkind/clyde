package capture

import "context"

func (s *Store) PruneHourFiles(ctx context.Context) error {
	return s.pruneHourFiles(ctx)
}
