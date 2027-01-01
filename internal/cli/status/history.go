package status

import (
	"strconv"
	"time"

	daemonsvc "goodkind.io/clyde/internal/daemon"
	lmstatus "goodkind.io/lm-semantic-search/status"
)

func (snapshot statusSnapshot) readHistory(since time.Duration) []daemonsvc.MetricsWindowReport {
	if since == 0 {
		return daemonsvc.MetricsWindowsFromRollup(snapshot.readAt)
	}

	report := daemonsvc.MetricsHistoryFromConfig(since, snapshot.readAt)
	if snapshot.providersErr != nil {
		report.Coverage.Complete = false
		report.Warnings = append(report.Warnings, "live provider statistics unavailable")
	} else {
		daemonsvc.ApplyCurrentProviderSnapshot(
			&report,
			snapshot.providers.Providers,
			time.Unix(snapshot.providers.LoadedAtUnix, 0),
		)
	}

	return []daemonsvc.MetricsWindowReport{{Label: "since", Report: report}}
}

// A window already measures changes over time. A second delta between
// refreshes would compare overlapping windows.
func historyFields(window daemonsvc.MetricsWindowReport) []lmstatus.Field {
	group := "history." + window.Label
	prefix := group + "."
	report := window.Report

	fields := []lmstatus.Field{
		textField(group, prefix+"window.since", report.Window.Since.UTC().Format(time.RFC3339Nano)),
		textField(group, prefix+"window.until", report.Window.Until.UTC().Format(time.RFC3339Nano)),
		boolField(group, prefix+"coverage.complete", report.Coverage.Complete),
		intField(group, prefix+"restarts", int64(report.Restarts), "restarts"),
	}
	for index, warning := range report.Warnings {
		fields = append(fields, textField(group, prefix+"warnings."+strconv.Itoa(index), warning))
	}

	for _, sample := range report.Indexing {
		fields = append(
			fields,
			intField(group, prefix+sample.Name+".current", sample.Value, sample.Unit),
		)
	}

	metrics := report.Metrics
	counter := func(name, unit string, value daemonsvc.MetricsCounter) {
		key := prefix + name + "."
		fields = append(
			fields,
			optionalInt(group, key+"delta", value.Delta, unit),
			optionalInt(group, key+"current", value.Current, unit),
			optionalFloat(group, key+"rate_per_second", value.RatePerSecond, unit+"_per_second"),
		)
	}
	counter("requests", "requests", metrics.Requests)
	counter("completed", "requests", metrics.Completed)
	counter("failed", "requests", metrics.Failed)
	counter("cancelled", "requests", metrics.Cancelled)
	counter("bytes_in", "bytes", metrics.BytesIn)
	counter("bytes_out", "bytes", metrics.BytesOut)
	counter("input_tokens", "tokens", metrics.InputTokens)
	counter("output_tokens", "tokens", metrics.OutputTokens)
	counter("cache_tokens", "tokens", metrics.CacheTokens)
	counter("cost_microcents", "microcents", metrics.CostMicrocents)

	fields = append(fields, gaugeFields(group, "inflight", "requests", metrics.Inflight)...)
	fields = append(fields, gaugeFields(group, "streaming", "streams", metrics.Streaming)...)

	fields = append(fields, durationFields(group, "total", report.TimeBreakdown.Total)...)
	for _, stage := range report.TimeBreakdown.Stages {
		fields = append(
			fields,
			durationFields(group, "stages."+stage.Name, stage.MetricsDuration)...,
		)
	}

	fields = append(
		fields,
		optionalInt(group, prefix+"unattributed_duration_ms", report.UnattributedDurationMS, "ms"),
	)
	for i := range fields {
		fields[i].NoDelta = true
	}

	return fields
}

func optionalFloat(group, name string, value *float64, unit string) lmstatus.Field {
	field := lmstatus.Field{
		Group:   group,
		Name:    name,
		Unit:    unit,
		Value:   lmstatus.Value{},
		NoDelta: true,
	}
	if value != nil {
		field.Value = lmstatus.Float(*value)
	}

	return field
}

func gaugeFields(group, name, unit string, gauge daemonsvc.MetricsGauge) []lmstatus.Field {
	prefix := group + "." + name + "."

	return []lmstatus.Field{
		optionalInt(group, prefix+"current", gauge.Current, unit),
		optionalInt(group, prefix+"min", gauge.Min, unit),
		optionalFloat(group, prefix+"mean", gauge.Mean, unit),
		optionalInt(group, prefix+"max", gauge.Max, unit),
	}
}

func durationFields(group, name string, duration daemonsvc.MetricsDuration) []lmstatus.Field {
	prefix := group + ".time_breakdown." + name + "."

	return []lmstatus.Field{
		optionalInt(group, prefix+"calls", duration.Calls, "calls"),
		optionalInt(group, prefix+"total_ms", duration.TotalMS, "ms"),
		optionalFloat(group, prefix+"mean_ms", duration.MeanMS, "ms"),
		optionalInt(group, prefix+"p50_ms", duration.P50MS, "ms"),
		optionalInt(group, prefix+"p95_ms", duration.P95MS, "ms"),
		optionalInt(group, prefix+"max_ms", duration.MaxMS, "ms"),
	}
}
