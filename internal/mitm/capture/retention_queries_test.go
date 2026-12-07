package capture_test

import _ "embed"

//go:embed testdata/retention/count_drift_shapes.sql
var testCountDriftShapesSQL string

//go:embed testdata/retention/count_drift_checks.sql
var testCountDriftChecksSQL string

//go:embed testdata/retention/count_table.sql
var testCountTableSQL string

//go:embed testdata/retention/count_upstream_shapes.sql
var testCountUpstreamShapesSQL string

//go:embed testdata/retention/shape_seen_count.sql
var testShapeSeenCountSQL string

//go:embed testdata/retention/shape_dedup_counts.sql
var testShapeDedupCountsSQL string

//go:embed testdata/retention/count_claude_shapes.sql
var testCountClaudeShapesSQL string

//go:embed testdata/retention/count_claude_baselines.sql
var testCountClaudeBaselinesSQL string

//go:embed testdata/retention/baseline_diff_counts.sql
var testBaselineDiffCountsSQL string

//go:embed testdata/retention/drift_check_counts.sql
var testDriftCheckCountsSQL string
