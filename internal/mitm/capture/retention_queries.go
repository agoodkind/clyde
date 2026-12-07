package capture

import _ "embed"

//go:embed sql/retention_history.sql
var retentionHistorySQL string
