package daemon

import (
	"encoding/json"
	"time"

	"goodkind.io/lm-semantic-search/indexmetrics"
)

func (report *MetricsHistoryReport) observeIndexing(
	line []byte,
	recordedAt time.Time,
	input MetricsHistoryInput,
) {
	if input.Now.IsZero() || recordedAt.Before(input.Since) || !recordedAt.After(report.indexTime) {
		return
	}

	var sample struct {
		Measurements []indexmetrics.Metric `json:"measurements"`
	}
	if err := json.Unmarshal(line, &sample); err != nil {
		addMetricsWarning(report, "invalid indexing counters")

		return
	}

	report.Indexing = sample.Measurements
	report.indexTime = recordedAt
}
