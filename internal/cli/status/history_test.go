package status

import (
	"bytes"
	"strings"
	"testing"

	daemonsvc "goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/providerid"
	lmstatus "goodkind.io/lm-semantic-search/status"
)

func TestStatusRejectsInvalidHistoryWindow(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"0", "-1h", "invalid"} {
		command := NewCmd(nil)
		command.SetArgs([]string{"--since", value})
		command.SilenceErrors = true
		command.SilenceUsage = true
		if err := command.ExecuteContext(t.Context()); err == nil ||
			!strings.Contains(err.Error(), "since") {
			t.Fatalf("--since %q returned %v", value, err)
		}
	}
}

func TestStatusIncludesHistoryAndLiveMetrics(t *testing.T) {
	t.Parallel()

	snapshot := testSnapshot()
	snapshot.providers.LoadedAtUnix = 1700000000
	snapshot.providers.EmittedAtUnix = 1700000042
	snapshot.mitm.CACertPath = "/tmp/ca.crt"
	snapshot.mitm.CAKeyPath = "/tmp/ca.key"
	snapshot.providers.Providers = []daemonsvc.ProviderStats{
		{
			Provider:                   providerid.ProviderClaude,
			CacheCreationTokens:        20,
			DerivedCacheCreationTokens: 15,
			HitRatio:                   0.125,
			EstimatedCostMicrocents:    200,
		},
	}
	count := int64(10)
	mean := 1.5
	snapshot.history = []daemonsvc.MetricsWindowReport{
		{
			Label: "1h",
			Report: daemonsvc.MetricsHistoryReport{
				Metrics: daemonsvc.MetricsValues{
					Requests: daemonsvc.MetricsCounter{Delta: &count, RatePerSecond: &mean},
					Inflight: daemonsvc.MetricsGauge{Mean: &mean},
				},
				TimeBreakdown: daemonsvc.MetricsTimeBreakdown{
					Stages: []daemonsvc.MetricsStageDuration{
						{
							Name:            "provider_total",
							MetricsDuration: daemonsvc.MetricsDuration{P95MS: &count},
						},
					},
				},
				Restarts:               2,
				UnattributedDurationMS: &count,
				Warnings:               []string{"partial history"},
			},
		},
	}

	view := buildSnapshot(snapshot, "test")
	body := lmstatus.Dump(view)

	for _, want := range []string{
		"supervisor.socket_exists true",
		"providers.loaded_at_unix 1700000000 s",
		"providers.emitted_at_unix 1700000042 s",
		"mitm.ca_cert_path /tmp/ca.crt",
		"mitm.ca_key_path /tmp/ca.key",
		"cursor_raw_indexing.enabled null",
		"provider.claude.cache_creation_tokens 20 tokens",
		"provider.claude.derived_cache_creation_tokens 15 tokens",
		"provider.claude.hit_ratio 0.125",
		"provider.claude.estimated_cost_microcents 200 microcents",
		"history.1h.coverage.complete false",
		"history.1h.restarts 2 restarts",
		"history.1h.requests.delta 10 requests",
		"history.1h.requests.rate_per_second 1.5 requests_per_second",
		"history.1h.failed.delta null requests",
		"history.1h.inflight.mean 1.5 requests",
		"history.1h.time_breakdown.stages.provider_total.p95_ms 10 ms",
		"history.1h.unattributed_duration_ms 10 ms",
		"history.1h.warnings.0 partial history",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("status omitted %q", want)
		}
	}

	var encoded bytes.Buffer
	if err := lmstatus.WriteJSON(&encoded, view); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(
		encoded.String(),
		`"history.1h.failed.delta":{"value":null,"unit":"requests"}`,
	) {
		t.Errorf("status JSON lost the distinction between missing and zero failures")
	}
}
