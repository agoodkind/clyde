package capture

import "context"

func (s *Store) PruneHourFiles(ctx context.Context) error {
	return s.pruneHourFiles(ctx)
}

func (s *Store) RunRetentionPass(ctx context.Context) {
	s.prune(ctx)
}
