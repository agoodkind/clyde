package daemon

import (
	"context"
	"time"

	clydev1 "goodkind.io/clyde/api/clyde/v1"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/loginventory"
)

// LogsInventory returns the daemon's inventory of log file metadata. A positive
// largestFileLimit limits the list of largest files in each category. A true
// deep value forces a filesystem scan.
//
// The following call lists up to five of the largest files in each category.
//
//	inventory, err := LogsInventory(ctx, stateRoot, 5, false)
//	if err != nil {
//		return err
//	}
//	fmt.Println(inventory.TotalBytes)
func LogsInventory(
	ctx context.Context,
	stateRoot string,
	largestFileLimit int,
	deep bool,
) (loginventory.Inventory, error) {
	client, err := connectDaemon(ctx)
	if err != nil {
		return loginventory.Inventory{}, err
	}

	defer func() { _ = client.conn.Close() }()

	rpcCtx, cancel := context.WithTimeout(ctx, queryClientRPCTimeout)
	defer cancel()
	resp, err := client.rpc.LogsInventory(
		rpcCtx,
		&clydev1.LogsInventoryRequest{
			StateRoot:        stateRoot,
			LargestFileLimit: int64(largestFileLimit),
			Deep:             deep,
		},
	)
	if err != nil {
		return loginventory.Inventory{}, daemonRPCError(rpcCtx, "logs inventory", err)
	}

	return logsInventoryFromProto(resp), nil
}

func logsInventoryFromProto(resp *clydev1.LogsInventoryResponse) loginventory.Inventory {
	generated := time.Time{}
	if resp.GetGeneratedUnix() > 0 {
		generated = time.Unix(resp.GetGeneratedUnix(), 0)
	}

	return loginventory.Inventory{
		StateRoot:      resp.GetStateRoot(),
		Generated:      generated,
		Mode:           loginventory.InventoryMode(resp.GetMode()),
		CleanupEnabled: resp.GetCleanupEnabled(),
		Categories:     logsInventoryCategoriesFromProto(resp.GetCategories()),
	}
}

func logsInventoryCategoriesFromProto(
	wireCategories []*clydev1.LogsInventoryCategory,
) []loginventory.CategorySummary {
	categories := make([]loginventory.CategorySummary, 0, len(wireCategories))
	for _, wire := range wireCategories {
		categories = append(
			categories,
			loginventory.CategorySummary{
				Category:           loginventory.Category(wire.GetCategory()),
				Sink:               wire.GetSink(),
				Source:             loginventory.InventorySource(wire.GetSource()),
				Count:              int(wire.GetCount()),
				TotalBytes:         wire.GetTotalBytes(),
				LatestModified:     unixOrZero(wire.GetLatestModifiedUnix()),
				RepresentativePath: wire.GetRepresentativePath(),
				LastEventTimestamp: unixOrZero(wire.GetLastEventTimestampUnix()),
				LastEventRequestID: wire.GetLastEventRequestId(),
				LastCleanupResult: logsInventoryCleanupSummaryFromProto(
					wire.GetLastCleanupResult(),
				),
				CleanupEnabled: wire.GetCleanupEnabled(),
				Rotation:       logsInventoryRotationFromProto(wire.GetRotation()),
				Cleanup:        logsInventoryCleanupFromProto(wire.GetCleanup()),
				LargestFiles:   logsInventoryFilesFromProto(wire.GetLargestFiles()),
			},
		)
	}

	return categories
}

func logsInventoryRotationFromProto(wire *clydev1.LogsInventoryRotation) config.LoggingRotation {
	if wire == nil {
		return config.LoggingRotation{
			Enabled:    nil,
			MaxSizeMB:  0,
			MaxBackups: 0,
			MaxAgeDays: 0,
			Compress:   nil,
		}
	}

	return config.LoggingRotation{
		Enabled:    wire.Enabled,
		MaxSizeMB:  int(wire.GetMaxSizeMb()),
		MaxBackups: int(wire.GetMaxBackups()),
		MaxAgeDays: int(wire.GetMaxAgeDays()),
		Compress:   wire.Compress,
	}
}

func logsInventoryCleanupFromProto(wire *clydev1.LogsInventoryCleanup) config.LoggingCleanup {
	if wire == nil {
		return config.LoggingCleanup{
			Enabled:    nil,
			MaxAgeDays: nil,
			MaxBackups: nil,
			MaxTotalMB: nil,
		}
	}

	return config.LoggingCleanup{
		Enabled:    wire.Enabled,
		MaxAgeDays: int64PtrToIntPtr(wire.MaxAgeDays),
		MaxBackups: int64PtrToIntPtr(wire.MaxBackups),
		MaxTotalMB: int64PtrToIntPtr(wire.MaxTotalMb),
	}
}

func logsInventoryFilesFromProto(
	wireFiles []*clydev1.LogsInventoryFileSummary,
) []loginventory.FileSummary {
	files := make([]loginventory.FileSummary, 0, len(wireFiles))
	for _, wire := range wireFiles {
		files = append(
			files,
			loginventory.FileSummary{
				RelativePath: wire.GetRelativePath(),
				SizeBytes:    wire.GetSizeBytes(),
				Modified:     unixOrZero(wire.GetModifiedUnix()),
			},
		)
	}

	return files
}

func logsInventoryCleanupSummaryFromProto(
	wire *clydev1.LogsInventoryCleanupSummary,
) *loginventory.InventoryCleanupSummary {
	if wire == nil {
		return nil
	}

	return &loginventory.InventoryCleanupSummary{
		Timestamp:    unixOrZero(wire.GetTimestampUnix()),
		Root:         wire.GetRoot(),
		ScannedRoots: wire.GetScannedRoots(),
		Candidates:   int(wire.GetCandidates()),
		Deleted:      int(wire.GetDeleted()),
		BytesDeleted: wire.GetBytesDeleted(),
		Skipped:      wire.GetSkipped(),
		Errors:       wire.GetErrors(),
		DurationMS:   wire.GetDurationMs(),
	}
}

func unixOrZero(unix int64) time.Time {
	if unix <= 0 {
		return time.Time{}
	}

	return time.Unix(unix, 0)
}

func int64PtrToIntPtr(value *int64) *int {
	if value == nil {
		return nil
	}

	intValue := int(*value)

	return &intValue
}
