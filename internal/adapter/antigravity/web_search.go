package antigravity

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/replay"
)

const (
	defaultSyntheticWebSearchName = "search_web"
	fallbackSyntheticWebSearchPre = "clyde_web_search"
	maxWebSearchRounds            = 5
	webSearchMaxOutputTokens      = 2048
)

var syntheticWebSearchParameters = json.RawMessage(
	`{"type":"OBJECT","properties":{` +
		`"query":{"type":"STRING","description":"Search query to look up on the web."},` +
		`"domain":{"type":"STRING","description":"Optional domain to prioritize in search results."}` +
		`},"required":["query"]}`,
)

func pickSyntheticWebSearchName(functions []declaration) string {
	used := make(map[string]bool, len(functions))
	for _, fn := range functions {
		used[fn.Name] = true
	}

	if !used[defaultSyntheticWebSearchName] {
		return defaultSyntheticWebSearchName
	}

	if !used[fallbackSyntheticWebSearchPre] {
		return fallbackSyntheticWebSearchPre
	}

	for index := 2; ; index++ {
		candidate := fallbackSyntheticWebSearchPre + "_" + strconv.Itoa(index)
		if !used[candidate] {
			return candidate
		}
	}
}

func syntheticWebSearchDeclaration(name string) declaration {
	return declaration{
		Name:        name,
		Description: "Performs a live web search for a query and returns a summary with URL citations.",
		Parameters:  syntheticWebSearchParameters,
	}
}

type capturedToolEvent struct {
	call      openai.ToolCall
	signature string
}

type webSearchTurnInterceptor struct {
	downstream provider.EventWriter
	toolName   string

	clientCalls    []capturedToolEvent
	syntheticCalls []capturedToolEvent
	byCallID       map[string]*capturedToolEvent
}

func newWebSearchTurnInterceptor(
	downstream provider.EventWriter,
	toolName string,
) *webSearchTurnInterceptor {
	return &webSearchTurnInterceptor{
		downstream:     downstream,
		toolName:       toolName,
		clientCalls:    nil,
		syntheticCalls: nil,
		byCallID:       make(map[string]*capturedToolEvent),
	}
}

func (i *webSearchTurnInterceptor) WriteEvent(event render.Event) error {
	switch typed := event.(type) {
	case render.ToolCallDelta:
		for _, call := range typed.ToolCalls {
			entry := capturedToolEvent{call: call, signature: ""}
			if call.Function.Name == i.toolName {
				i.syntheticCalls = append(i.syntheticCalls, entry)
				i.byCallID[call.ID] = &i.syntheticCalls[len(i.syntheticCalls)-1]
			} else {
				i.clientCalls = append(i.clientCalls, entry)
				i.byCallID[call.ID] = &i.clientCalls[len(i.clientCalls)-1]
			}
		}

		return nil
	case render.ReplayMetadata:
		if typed.Part.Kind == render.SyntheticToolSignature && typed.Part.Ref != "" {
			if target, ok := i.byCallID[typed.Part.Ref]; ok {
				target.signature = typed.Part.Signature

				return nil
			}
		}
	}

	if i.downstream == nil {
		return nil
	}

	if err := i.downstream.WriteEvent(event); err != nil {
		slog.Warn("adapter.antigravity.web_search_event_write_failed", "err", err)

		return fmt.Errorf("write intercepted event: %w", err)
	}

	return nil
}

func (i *webSearchTurnInterceptor) Flush() error {
	if i.downstream == nil {
		return nil
	}

	if err := i.downstream.Flush(); err != nil {
		slog.Warn("adapter.antigravity.web_search_flush_failed", "err", err)

		return fmt.Errorf("flush intercepted stream: %w", err)
	}

	return nil
}

func (i *webSearchTurnInterceptor) flushClientCalls(searches []searchExchange) error {
	if i.downstream == nil {
		return nil
	}

	for index, entry := range i.clientCalls {
		call := entry.call
		call.Index = index
		if err := i.downstream.WriteEvent(render.ToolCallDelta{
			ToolCalls:        []openai.ToolCall{call},
			NativePatchInput: nil,
		}); err != nil {
			slog.Warn("adapter.antigravity.web_search_client_call_write_failed", "err", err)

			return fmt.Errorf("write client tool call: %w", err)
		}

		saved := toolSignaturePart(call.ID, entry.signature)
		// The first public call identifies this group in the private reply store.
		if index == 0 && len(searches) != 0 {
			body, err := json.Marshal(searches)
			if err != nil {
				return fmt.Errorf("encode parallel web searches: %w", err)
			}

			saved.Body = string(body)
		}

		if saved.Signature != "" || saved.Body != "" {
			if err := i.downstream.WriteEvent(render.ReplayMetadata{Part: saved}); err != nil {
				slog.Warn("adapter.antigravity.web_search_signature_write_failed", "err", err)

				return fmt.Errorf("write client tool signature: %w", err)
			}
		}
	}

	return nil
}

type syntheticSearchArgs struct {
	Query  string `json:"query"`
	Domain string `json:"domain"`
}

func parseSyntheticSearchArgs(raw string) syntheticSearchArgs {
	var parsed syntheticSearchArgs
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		parsed.Query = strings.TrimSpace(raw)
	}

	parsed.Query = strings.TrimSpace(parsed.Query)
	parsed.Domain = strings.TrimSpace(parsed.Domain)

	return parsed
}

func (p *Provider) readPreparedGenerationWithWebSearch(
	ctx context.Context,
	token string,
	envelope CodeAssistEnvelope,
	headers http.Header,
	turn *keepAliveTurn,
	toolMapper toolNameMapper,
	writer provider.EventWriter,
	metadata EnvelopeMetadata,
	syntheticToolName string,
	webSearch *openai.WebSearchTool,
) (provider.Result, error) {
	var totalUsage openai.Usage
	var accumulatedResult provider.Result
	outboundToolName := toolMapper.outbound(syntheticToolName)
	currentEnvelope := envelope
	currentMetadata := metadata

	for round := 0; ; round++ {
		prepared, err := p.prepareGeneration(ctx, token, currentEnvelope, headers, currentMetadata)
		if err != nil {
			return provider.Result{}, err
		}

		interceptor := newWebSearchTurnInterceptor(writer, syntheticToolName)
		if tracked := p.trackDeliveries(ctx, &currentEnvelope, writer); tracked != nil {
			interceptor.downstream = tracked
		}

		var streamWriter provider.EventWriter = interceptor
		if toolMapper.active() {
			streamWriter = toolMapper.newEventWriter(interceptor)
		}

		var roundTurn *keepAliveTurn
		if round == 0 {
			roundTurn = turn
		}

		roundResult, err := p.executeStream(ctx, prepared, streamWriter, roundTurn)
		toolMapper.restoreResult(&roundResult)
		if err != nil {
			return roundResult, err
		}

		addUsage(&totalUsage, roundResult.Usage)
		accumulatedResult = roundResult
		var searches []searchExchange
		if len(interceptor.syntheticCalls) > 0 && round < maxWebSearchRounds {
			searches, err = p.executeSearches(
				ctx,
				token,
				headers,
				writer,
				currentMetadata,
				outboundToolName,
				interceptor.syntheticCalls,
				len(interceptor.clientCalls) == 0,
				webSearch,
				&totalUsage,
			)
			if err != nil {
				return accumulatedResult, err
			}
		}

		accumulatedResult.Usage = totalUsage
		if len(searches) == 0 || len(interceptor.clientCalls) > 0 {
			if err := interceptor.flushClientCalls(searches); err != nil {
				return accumulatedResult, err
			}

			accumulatedResult.ToolCallCount = len(interceptor.clientCalls)
			accumulatedResult.ToolCallNames = clientToolCallNames(interceptor.clientCalls)
			if len(interceptor.clientCalls) == 0 && accumulatedResult.FinishReason == "tool_calls" {
				accumulatedResult.FinishReason = "stop"
			}

			return accumulatedResult, nil
		}

		calls := content{Role: roleModel, Parts: nil}
		results := content{Role: roleModel, Parts: nil}
		insertSearches(searches, &calls, &results)
		currentEnvelope.Request.Contents = append(currentEnvelope.Request.Contents, calls, results)
		advanceEnvelopeMetadata(&currentEnvelope, &currentMetadata, p.now().UnixMilli())
	}
}

func (p *Provider) executeSearches(
	ctx context.Context,
	token string,
	headers http.Header,
	writer provider.EventWriter,
	metadata EnvelopeMetadata,
	outboundToolName string,
	syntheticCalls []capturedToolEvent,
	standalone bool,
	webSearch *openai.WebSearchTool,
	totalUsage *openai.Usage,
) ([]searchExchange, error) {
	searches := make([]searchExchange, 0, len(syntheticCalls))

	for _, captured := range syntheticCalls {
		args := parseSyntheticSearchArgs(captured.call.Function.Arguments)
		searchID := cmp.Or(captured.call.ID, "ws_"+replay.NewID())

		if err := emitWebSearchStatus(
			writer,
			searchID,
			"in_progress",
			args.Query,
			nil,
		); err != nil {
			return nil, err
		}

		searchText, searchUsage, searchErr := p.executeGoogleSearchSubrequest(
			ctx,
			token,
			headers,
			metadata,
			args,
			webSearch,
		)
		addUsage(totalUsage, searchUsage)
		if searchErr != nil {
			slog.WarnContext(
				ctx,
				"adapter.antigravity.web_search_subrequest_failed",
				"concern",
				"adapter.providers.antigravity",
				"err",
				searchErr,
			)
			searchText = "Web search failed: " + searchErr.Error()
		}

		captured.call.ID = searchID

		searches = append(
			searches,
			searchExchange{
				Index: captured.call.Index,
				Call: syntheticCallModelPart(
					captured,
					outboundToolName,
					captured.call.Index == 0,
				),
				Result: functionResponsePart(&functionResponse{
					ID:       captured.call.ID,
					Name:     outboundToolName,
					Response: functionOutput{Output: searchText},
					Parts:    nil,
				}),
			},
		)
		var saved *render.SyntheticPart
		if standalone {
			data, err := json.Marshal(searches[len(searches)-1:])
			if err != nil {
				return nil, fmt.Errorf("encode standalone search: %w", err)
			}

			entry := toolSignaturePart(searchID, captured.signature)
			entry.Body = string(data)
			saved = &entry
		}

		if err := emitWebSearchStatus(
			writer,
			searchID,
			"completed",
			args.Query,
			saved,
		); err != nil {
			return nil, err
		}
	}

	return searches, nil
}

func emitWebSearchStatus(
	writer provider.EventWriter,
	searchID string,
	status string,
	query string,
	saved *render.SyntheticPart,
) error {
	if writer == nil {
		return nil
	}

	if err := writer.WriteEvent(render.WebSearchCall{
		ID:     searchID,
		Status: status,
		Query:  query,
		Replay: saved,
	}); err != nil {
		slog.Warn(
			"adapter.antigravity.web_search_status_write_failed",
			"status",
			status,
			"err",
			err,
		)

		return fmt.Errorf("write web_search_call %s: %w", status, err)
	}

	return nil
}

func syntheticCallModelPart(captured capturedToolEvent, outboundName string, isFirst bool) part {
	sig := captured.signature
	if isFirst && sig == "" {
		sig = skipThoughtSignatureValidator
	}

	rawArgs := json.RawMessage(captured.call.Function.Arguments)
	if len(rawArgs) == 0 || !json.Valid(rawArgs) {
		rawArgs = json.RawMessage(`{}`)
	}

	return part{
		Text:             nil,
		Thought:          false,
		InlineData:       nil,
		FunctionCall:     &functionCall{ID: captured.call.ID, Name: outboundName, Args: rawArgs},
		FunctionResponse: nil,
		ThoughtSignature: sig,
	}
}

func advanceEnvelopeMetadata(
	envelope *CodeAssistEnvelope,
	metadata *EnvelopeMetadata,
	nowMillis int64,
) {
	metadata.Step = len(envelope.Request.Contents)
	metadata.Turn = countModelTurns(envelope.Request.Contents)
	metadata.UnixMillis = nowMillis
	envelope.RequestID = newRequestID(*metadata)
	if envelope.Request.Labels != nil {
		updatedLabels := *envelope.Request.Labels
		updatedLabels.LastStepIndex = strconv.Itoa(max(metadata.Step-1, 0))
		updatedLabels.RequestID = fmt.Sprintf(
			"%s-%d",
			updatedLabels.TrajectoryID,
			max(metadata.Turn, 0),
		)
		envelope.Request.Labels = &updatedLabels
	}
}

type googleSearchCollector struct {
	text       strings.Builder
	references []openai.ResponsesAnnotation
}

func (c *googleSearchCollector) WriteEvent(event render.Event) error {
	switch typed := event.(type) {
	case render.TextDelta:
		c.text.WriteString(typed.Text)
	case render.Reference:
		c.references = append(c.references, typed.Annotation)
	}

	return nil
}

func (c *googleSearchCollector) Flush() error { return nil }

func (p *Provider) executeGoogleSearchSubrequest(
	ctx context.Context,
	token string,
	headers http.Header,
	parentMetadata EnvelopeMetadata,
	args syntheticSearchArgs,
	webSearch *openai.WebSearchTool,
) (string, openai.Usage, error) {
	prompt := buildGoogleSearchPrompt(args, webSearch)
	maxOut := webSearchMaxOutputTokens
	subBody := GenerateContentRequest{
		reports:           nil,
		SystemInstruction: nil,
		Contents: []content{
			{
				Role:  roleUser,
				Parts: []part{textPart(prompt)},
			},
		},
		Tools:      []tool{{FunctionDeclarations: nil, GoogleSearch: newGoogleSearchTool()}},
		ToolConfig: nil,
		GenerationConfig: generationConfig{
			MaxOutputTokens:  &maxOut,
			StopSequences:    nil,
			Temperature:      nil,
			TopP:             nil,
			ResponseMIMEType: "",
			ResponseSchema:   nil,
			Thinking:         nil,
		},
	}

	subMeta := EnvelopeMetadata{
		Model:          parentMetadata.Model,
		Project:        parentMetadata.Project,
		ConversationID: parentMetadata.ConversationID,
		SessionID:      parentMetadata.SessionID,
		UnixMillis:     p.now().UnixMilli(),
		UUID:           replay.NewID(),
		Step:           1,
		Turn:           0,
		Execution:      0,
		Labels:         nil,
	}
	subEnvelope, err := NewCodeAssistEnvelope(subBody, subMeta)
	if err != nil {
		return "", openai.Usage{}, err
	}

	prepared, err := p.prepareGeneration(ctx, token, subEnvelope, headers, subMeta)
	if err != nil {
		return "", openai.Usage{}, err
	}

	collector := &googleSearchCollector{text: strings.Builder{}, references: nil}
	result, err := p.executeStream(ctx, prepared, collector, nil)
	if err != nil {
		return "", result.Usage, err
	}

	return formatGoogleSearchResult(
		collector.text.String(),
		collector.references,
	), result.Usage, nil
}

func buildGoogleSearchPrompt(args syntheticSearchArgs, webSearch *openai.WebSearchTool) string {
	var builder strings.Builder
	builder.WriteString(
		"Search the web and provide a concise, factual summary with sources for the following query:\n",
	)
	builder.WriteString(args.Query)

	var domains []string
	if args.Domain != "" {
		domains = append(domains, args.Domain)
	}

	if webSearch != nil {
		for _, d := range webSearch.AllowedDomains {
			trimmed := strings.TrimSpace(d)
			if trimmed != "" && !slices.Contains(domains, trimmed) {
				domains = append(domains, trimmed)
			}
		}
	}

	if len(domains) > 0 {
		builder.WriteString("\nPrioritize sources from: ")
		builder.WriteString(strings.Join(domains, ", "))
	}

	return builder.String()
}

func formatGoogleSearchResult(summary string, references []openai.ResponsesAnnotation) string {
	var builder strings.Builder
	trimmed := strings.TrimSpace(summary)
	if trimmed != "" {
		builder.WriteString(trimmed)
	}

	if lines := formatReferenceLines(references); len(lines) > 0 {
		if builder.Len() > 0 {
			builder.WriteString("\n\nSources:\n")
		} else {
			builder.WriteString("Sources:\n")
		}

		builder.WriteString(strings.Join(lines, "\n"))
	}

	if builder.Len() == 0 {
		return "No web search results found."
	}

	return builder.String()
}

func formatReferenceLines(references []openai.ResponsesAnnotation) []string {
	if len(references) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(references))
	lines := make([]string, 0, len(references))

	for _, ref := range references {
		url := strings.TrimSpace(ref.URL)
		if url == "" || seen[url] {
			continue
		}

		seen[url] = true
		title := strings.TrimSpace(ref.Title)
		if title != "" {
			lines = append(lines, "- "+title+": "+url)
		} else {
			lines = append(lines, "- "+url)
		}
	}

	return lines
}

func addUsage(dst *openai.Usage, src openai.Usage) {
	dst.PromptTokens += src.PromptTokens
	dst.CompletionTokens += src.CompletionTokens
	dst.TotalTokens += src.TotalTokens
	if src.PromptTokensDetails != nil {
		if dst.PromptTokensDetails == nil {
			dst.PromptTokensDetails = &openai.PromptTokensDetails{
				CachedTokens:     0,
				CacheWriteTokens: nil,
			}
		}

		dst.PromptTokensDetails.CachedTokens += src.PromptTokensDetails.CachedTokens
		if src.PromptTokensDetails.CacheWriteTokens != nil {
			if dst.PromptTokensDetails.CacheWriteTokens == nil {
				dst.PromptTokensDetails.CacheWriteTokens = new(0)
			}

			*dst.PromptTokensDetails.CacheWriteTokens += *src.PromptTokensDetails.CacheWriteTokens
		}
	}

	if src.CompletionTokensDetails != nil {
		if dst.CompletionTokensDetails == nil {
			dst.CompletionTokensDetails = &openai.CompletionTokensDetails{ReasoningTokens: 0}
		}

		dst.CompletionTokensDetails.ReasoningTokens += src.CompletionTokensDetails.ReasoningTokens
	}
}

func clientToolCallNames(calls []capturedToolEvent) []string {
	var names []string

	for _, entry := range calls {
		if entry.call.Function.Name != "" && !slices.Contains(names, entry.call.Function.Name) {
			names = append(names, entry.call.Function.Name)
		}
	}

	return names
}
