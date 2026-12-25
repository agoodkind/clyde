package antigravity

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
)

type toolNameMapper struct {
	forward map[string]string
	reverse map[string]string
}

func normalizeToolNameMap(configured map[string]string) map[string]string {
	if len(configured) == 0 {
		return nil
	}

	out := make(map[string]string, len(configured))
	for rawSource, rawTarget := range configured {
		source := strings.TrimSpace(rawSource)
		target := strings.TrimSpace(rawTarget)
		if source == "" || target == "" || source == target {
			continue
		}

		out[source] = target
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

func buildToolNameMapper(
	configured map[string]string,
	body GenerateContentRequest,
) toolNameMapper {
	if len(configured) == 0 {
		return toolNameMapper{forward: nil, reverse: nil}
	}

	present := collectRequestToolNames(body)
	if len(present) == 0 {
		return toolNameMapper{forward: nil, reverse: nil}
	}

	sources := make([]string, 0, len(configured))
	for source := range configured {
		sources = append(sources, source)
	}

	slices.Sort(sources)

	forward := make(map[string]string, len(sources))
	reverse := make(map[string]string, len(sources))

	for _, source := range sources {
		if !present[source] {
			continue
		}

		target := configured[source]
		if target == "" || target == source {
			continue
		}

		if present[target] {
			continue
		}

		if _, used := reverse[target]; used {
			continue
		}

		forward[source] = target
		reverse[target] = source
	}

	if len(forward) == 0 {
		return toolNameMapper{forward: nil, reverse: nil}
	}

	return toolNameMapper{forward: forward, reverse: reverse}
}

func collectRequestToolNames(body GenerateContentRequest) map[string]bool {
	names := make(map[string]bool)

	for _, group := range body.Tools {
		for _, decl := range group.FunctionDeclarations {
			if decl.Name != "" {
				names[decl.Name] = true
			}
		}
	}

	if body.ToolConfig != nil {
		for _, name := range body.ToolConfig.Calling.Names {
			if name != "" {
				names[name] = true
			}
		}
	}

	for _, item := range body.Contents {
		for _, entry := range item.Parts {
			if entry.FunctionCall != nil && entry.FunctionCall.Name != "" {
				names[entry.FunctionCall.Name] = true
			}

			if entry.FunctionResponse != nil && entry.FunctionResponse.Name != "" {
				names[entry.FunctionResponse.Name] = true
			}
		}
	}

	return names
}

func (mapper toolNameMapper) active() bool {
	return len(mapper.forward) > 0
}

func (mapper toolNameMapper) outbound(name string) string {
	if mapped, ok := mapper.forward[name]; ok {
		return mapped
	}

	return name
}

func (mapper toolNameMapper) inbound(name string) string {
	if original, ok := mapper.reverse[name]; ok {
		return original
	}

	return name
}

func (mapper toolNameMapper) applyToRequest(body *GenerateContentRequest) {
	if !mapper.active() {
		return
	}

	for groupIdx := range body.Tools {
		for declIdx := range body.Tools[groupIdx].FunctionDeclarations {
			current := body.Tools[groupIdx].FunctionDeclarations[declIdx].Name
			body.Tools[groupIdx].FunctionDeclarations[declIdx].Name = mapper.outbound(current)
		}
	}

	if body.ToolConfig != nil {
		for idx, name := range body.ToolConfig.Calling.Names {
			body.ToolConfig.Calling.Names[idx] = mapper.outbound(name)
		}
	}

	for contentIdx := range body.Contents {
		for partIdx := range body.Contents[contentIdx].Parts {
			entry := &body.Contents[contentIdx].Parts[partIdx]
			if entry.FunctionCall != nil {
				entry.FunctionCall.Name = mapper.outbound(entry.FunctionCall.Name)
			}

			if entry.FunctionResponse != nil {
				entry.FunctionResponse.Name = mapper.outbound(entry.FunctionResponse.Name)
			}
		}
	}
}

func (mapper toolNameMapper) newEventWriter(
	writer provider.EventWriter,
) *toolNameRewritingWriter {
	return &toolNameRewritingWriter{
		inner:  writer,
		mapper: mapper,
	}
}

func (mapper toolNameMapper) restoreResult(result *provider.Result) {
	if !mapper.active() || len(result.ToolCallNames) == 0 {
		return
	}

	restored := make([]string, 0, len(result.ToolCallNames))
	for _, name := range result.ToolCallNames {
		original := mapper.inbound(name)
		if !slices.Contains(restored, original) {
			restored = append(restored, original)
		}
	}

	result.ToolCallNames = restored
}

type toolNameRewritingWriter struct {
	inner  provider.EventWriter
	mapper toolNameMapper
}

func (writer *toolNameRewritingWriter) WriteEvent(event render.Event) error {
	delta, ok := event.(render.ToolCallDelta)
	if !ok || len(delta.ToolCalls) == 0 {
		if err := writer.inner.WriteEvent(event); err != nil {
			slog.Warn("adapter.antigravity.tool_mapper_write_failed", "err", err)

			return fmt.Errorf("write event through tool mapper: %w", err)
		}

		return nil
	}

	rewritten := make([]openai.ToolCall, len(delta.ToolCalls))
	copy(rewritten, delta.ToolCalls)

	for idx := range rewritten {
		rewritten[idx].Function.Name = writer.mapper.inbound(rewritten[idx].Function.Name)
	}

	delta.ToolCalls = rewritten

	if err := writer.inner.WriteEvent(delta); err != nil {
		slog.Warn("adapter.antigravity.tool_mapper_write_failed", "err", err)

		return fmt.Errorf("write remapped tool call event: %w", err)
	}

	return nil
}

func (writer *toolNameRewritingWriter) Flush() error {
	if err := writer.inner.Flush(); err != nil {
		slog.Warn("adapter.antigravity.tool_mapper_flush_failed", "err", err)

		return fmt.Errorf("flush tool mapper writer: %w", err)
	}

	return nil
}
