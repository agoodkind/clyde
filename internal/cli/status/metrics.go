package status

import (
	"net"
	"strconv"
	"strings"
	"time"

	lmstatus "goodkind.io/lm-semantic-search/status"

	daemonsvc "goodkind.io/clyde/internal/daemon"
)

const (
	familyIPv6 = "ipv6"
	familyIPv4 = "ipv4"
)

func textField(group, name, value string) lmstatus.Field {
	return lmstatus.Field{
		Group:   group,
		Name:    name,
		Unit:    "",
		Value:   lmstatus.Text(value),
		NoDelta: false,
	}
}

func intField(group, name string, value int64, unit string) lmstatus.Field {
	return lmstatus.Field{
		Group:   group,
		Name:    name,
		Unit:    unit,
		Value:   lmstatus.Int(value),
		NoDelta: false,
	}
}

func boolField(group, name string, value bool) lmstatus.Field {
	return lmstatus.Field{
		Group:   group,
		Name:    name,
		Unit:    "",
		Value:   lmstatus.Bool(value),
		NoDelta: false,
	}
}

func addressFamily(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}

	if strings.Contains(host, ":") {
		return familyIPv6
	}

	return familyIPv4
}

func buildSnapshot(snapshot statusSnapshot, build string) lmstatus.Snapshot {
	runID := ""
	if snapshot.report.SupervisorPID > 0 {
		pid := strconv.Itoa(snapshot.report.SupervisorPID)
		runID = pid + ":" + strconv.FormatInt(snapshot.providers.LoadedAtUnix, 10)
	}

	return lmstatus.Snapshot{
		Title:   "clyde  version=" + build,
		Details: nil,
		Notices: nil,
		Identity: []lmstatus.Field{
			textField("status", "status.read_at", snapshot.readAt.UTC().Format(time.RFC3339)),
		},
		RunID:    runID,
		Counters: buildFields(snapshot),
		Activity: nil,
		History:  nil,
	}
}

type adapterListener string

const (
	openAIListener adapterListener = "adapter"
	cursorListener adapterListener = "adapter.cursor"
)

func buildFields(snapshot statusSnapshot) []lmstatus.Field {
	fields := daemonFields(snapshot)
	fields = append(fields, semanticFields(snapshot.report.Runtime)...)
	fields = appendFreshness(fields, snapshot)

	fields = appendConnections(fields, snapshot)
	for _, window := range snapshot.history {
		fields = append(fields, historyFields(window)...)
	}

	return fields
}

func daemonFields(snapshot statusSnapshot) []lmstatus.Field {
	fields := []lmstatus.Field{
		boolField("daemon", "daemon.responding", snapshot.report.DaemonResponding),
		textField("daemon", "daemon.socket", snapshot.report.DaemonSocketPath),
		boolField("daemon", "daemon.socket_exists", snapshot.report.DaemonSocketExists),
	}
	if snapshot.report.DaemonError != "" {
		fields = append(fields, textField("daemon", "daemon.error", snapshot.report.DaemonError))
	}

	supervisorPID := intField("daemon", "supervisor.pid", int64(snapshot.report.SupervisorPID), "")
	supervisorPID.NoDelta = true
	fields = append(
		fields,
		textField("daemon", "supervisor.socket", snapshot.report.SupervisorSocketPath),
		boolField("daemon", "supervisor.socket_exists", snapshot.report.SupervisorSocketExists),
		boolField("daemon", "supervisor.responding", snapshot.report.SupervisorResponding),
		supervisorPID,
		textField("daemon", "supervisor.fingerprint", snapshot.report.SupervisorFingerprint),
	)
	if snapshot.report.SupervisorError != "" {
		fields = append(
			fields,
			textField("daemon", "supervisor.error", snapshot.report.SupervisorError),
		)
	}

	workerPids := make([]string, 0, len(snapshot.report.WorkerPIDs))
	for _, pid := range snapshot.report.WorkerPIDs {
		workerPids = append(workerPids, strconv.Itoa(pid))
	}

	fields = append(fields, textField("daemon", "worker.pids", strings.Join(workerPids, ",")))
	if snapshot.report.WorkerError != "" {
		fields = append(fields, textField("daemon", "worker.error", snapshot.report.WorkerError))
	}

	if snapshot.report.LaunchdTarget != "" {
		fields = append(
			fields,
			textField("daemon", "launchd.target", snapshot.report.LaunchdTarget),
		)
	}

	if snapshot.report.LaunchdError != "" {
		fields = append(fields, textField("daemon", "launchd.error", snapshot.report.LaunchdError))
	}

	return append(fields, runtimeFields(snapshot.report.Runtime)...)
}

func runtimeFields(runtime *daemonsvc.RuntimeStatus) []lmstatus.Field {
	fields := []lmstatus.Field{boolField("daemon", "runtime.available", runtime != nil)}
	if runtime == nil {
		return fields
	}

	fields = append(
		fields,
		optionalBool("daemon", "cursor_raw_indexing.enabled", runtime.CursorRawIndexingEnabled),
		boolField("daemon", "profiling.enabled", runtime.Profiling != nil),
	)
	if runtime.Profiling != nil {
		fields = append(fields, listenerFields("profiling", *runtime.Profiling)...)
	}

	for index, listener := range runtime.Listeners {
		fields = append(fields, listenerFields("listener."+strconv.Itoa(index), listener)...)
	}

	for _, listener := range runtime.Listeners {
		switch adapterListener(listener.Name) {
		case openAIListener:
			fields = append(
				fields,
				textField("adapter", "adapter.openai.address", listener.Address),
			)
		case cursorListener:
			fields = append(
				fields,
				textField("adapter", "adapter.cursor.address", listener.Address),
			)
		}
	}

	return fields
}

func listenerFields(prefix string, listener daemonsvc.BoundListenerStatus) []lmstatus.Field {
	return []lmstatus.Field{
		textField("listeners", prefix+".name", listener.Name),
		textField("listeners", prefix+".network", listener.Network),
		textField("listeners", prefix+".address", listener.Address),
	}
}

func appendFreshness(fields []lmstatus.Field, snapshot statusSnapshot) []lmstatus.Field {
	if snapshot.freshnessErr != nil {
		fields = append(
			fields,
			textField(
				"semantic_freshness",
				"semantic_freshness.error",
				snapshot.freshnessErr.Error(),
			),
		)
	} else {
		lastSync := lmstatus.Field{
			Group:   "semantic_freshness",
			Name:    "semantic_freshness.last_sync",
			Unit:    "",
			Value:   lmstatus.Value{},
			NoDelta: false,
		}
		if snapshot.freshness.LastSyncUnix > 0 {
			lastSync.Value = lmstatus.Text(
				time.Unix(snapshot.freshness.LastSyncUnix, 0).Format(time.RFC3339),
			)
		}

		fields = append(
			fields,
			intField(
				"semantic_freshness",
				"semantic_freshness.manifest",
				int64(snapshot.freshness.Manifest),
				"conversations",
			),
			intField(
				"semantic_freshness",
				"semantic_freshness.needed",
				int64(snapshot.freshness.Needed),
				"conversations",
			),
			intField(
				"semantic_freshness",
				"semantic_freshness.embedded",
				int64(snapshot.freshness.Embedded),
				"conversations",
			),
			intField(
				"semantic_freshness",
				"semantic_freshness.pending",
				int64(snapshot.freshness.Pending),
				"conversations",
			),
			lastSync,
		)
	}

	return fields
}

func appendConnections(fields []lmstatus.Field, snapshot statusSnapshot) []lmstatus.Field {
	if snapshot.providersErr != nil {
		fields = append(
			fields,
			textField("providers", "providers.error", snapshot.providersErr.Error()),
		)
	} else {
		fields = append(fields, providerFields(snapshot.providers)...)
	}

	if snapshot.mitmErr != nil {
		fields = append(fields, textField("mitm", "mitm.error", snapshot.mitmErr.Error()))
	} else {
		fields = append(
			fields,
			textField("mitm", "mitm.ca_cert_path", snapshot.mitm.CACertPath),
			textField("mitm", "mitm.ca_key_path", snapshot.mitm.CAKeyPath),
		)

		for _, listener := range snapshot.mitm.Listeners {
			prefix := "mitm." + listener.ID + "." + addressFamily(listener.Address) + "."
			fields = append(
				fields,
				textField("mitm", prefix+"address", listener.Address),
				boolField("mitm", prefix+"up", listener.Up),
			)
		}
	}

	return fields
}

func providerFields(snapshot daemonsvc.ProviderStatsSnapshot) []lmstatus.Field {
	const group = "providers"
	fields := []lmstatus.Field{
		unixSeconds(group, "providers.loaded_at_unix", snapshot.LoadedAtUnix),
		unixSeconds(group, "providers.emitted_at_unix", snapshot.EmittedAtUnix),
	}
	counts := make(map[string]int)

	for _, provider := range snapshot.Providers {
		counts[provider.Provider.String()]++
	}

	for index, provider := range snapshot.Providers {
		name := provider.Provider.String()
		prefix := "provider." + name + "."
		if counts[name] > 1 {
			prefix += strconv.Itoa(index) + "."
		}

		fields = append(
			fields,
			textField(group, prefix+"provider_detail", provider.ProviderDetail),
			intField(group, prefix+"requests", int64(provider.Requests), "requests"),
			intField(group, prefix+"inflight", int64(provider.Inflight), "requests"),
			intField(group, prefix+"streaming", int64(provider.Streaming), "streams"),
			intField(group, prefix+"input_tokens", provider.InputTokens, "tokens"),
			intField(group, prefix+"output_tokens", provider.OutputTokens, "tokens"),
			intField(group, prefix+"cache_read_tokens", provider.CacheReadTokens, "tokens"),
			intField(group, prefix+"cache_creation_tokens", provider.CacheCreationTokens, "tokens"),
			intField(
				group,
				prefix+"derived_cache_creation_tokens",
				provider.DerivedCacheCreationTokens,
				"tokens",
			),
			optionalFloat(group, prefix+"hit_ratio", &provider.HitRatio, ""),
			intField(
				group,
				prefix+"estimated_cost_microcents",
				provider.EstimatedCostMicrocents,
				"microcents",
			),
			unixSeconds(group, prefix+"last_seen_unix", provider.LastSeenUnix),
		)
		if provider.Error != "" {
			fields = append(fields, textField(group, prefix+"error", provider.Error))
		}
	}

	return fields
}

func unixSeconds(group, name string, seconds int64) lmstatus.Field {
	var value *int64
	if seconds != 0 {
		value = &seconds
	}

	field := optionalInt(group, name, value, "s")
	field.NoDelta = true

	return field
}
