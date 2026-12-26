package antigravity

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"goodkind.io/clyde/internal/adapter/files"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
)

var (
	errOutputStore  = errors.New("configure adapter authentication to save generated media")
	errMediaPayload = errors.New("invalid generated media")
)

const citationHTTPS = "https"

type citation struct {
	URI   string `json:"uri"`
	Title string `json:"title"`
	Start int    `json:"startIndex"`
	End   int    `json:"endIndex"`
}

type citationMetadata struct {
	Citations []citation `json:"citations"`
	Sources   []citation `json:"citationSources"`
}

type groundingChunk struct {
	Web       *citation `json:"web"`
	Retrieved *citation `json:"retrievedContext"`
}

type groundingSupport struct {
	Segment struct {
		Start int `json:"startIndex"`
		End   int `json:"endIndex"`
		Part  int `json:"partIndex"`
	} `json:"segment"`
	Indices []int `json:"groundingChunkIndices"`
}

type groundingMetadata struct {
	Chunks   []groundingChunk   `json:"groundingChunks"`
	Supports []groundingSupport `json:"groundingSupports"`
}

func (candidate streamCandidate) sources() []citation {
	var sources []citation
	if candidate.Citations != nil {
		sources = append(sources, candidate.Citations.Citations...)
		sources = append(sources, candidate.Citations.Sources...)
	}

	grounding := candidate.Grounding
	if grounding == nil {
		return sources
	}

	for idx, chunk := range grounding.Chunks {
		source := chunk.Web
		if source == nil {
			source = chunk.Retrieved
		}

		if source == nil {
			continue
		}

		matched := false

		for _, support := range grounding.Supports {
			if !slices.Contains(support.Indices, idx) {
				continue
			}

			item := *source
			item.Start = support.Segment.Start
			item.End = support.Segment.End

			for n, part := range candidate.Content.Parts {
				if n >= support.Segment.Part {
					break
				}

				if !part.Thought {
					item.Start += len(part.Text)
					item.End += len(part.Text)
				}
			}

			sources = append(sources, item)
			matched = true
		}

		if !matched {
			sources = append(sources, *source)
		}
	}

	return sources
}

func (state *streamTranslator) writeSources(
	ctx context.Context,
	candidate streamCandidate,
	writer provider.EventWriter,
) error {
	for _, item := range candidate.sources() {
		link, err := url.Parse(item.URI)
		if err != nil || link.Host == "" ||
			(link.Scheme != citationHTTPS && link.Scheme != "http") {
			continue
		}

		if state.emitted == nil {
			state.emitted = make(map[citation]bool)
		}

		if state.emitted[item] {
			continue
		}

		state.emitted[item] = true
		full := state.answer.String()
		if len(full) == 0 {
			var part streamPart
			part.Text = item.URI
			if err = state.writePart(ctx, part, writer); err != nil {
				return err
			}

			full = state.answer.String()
		}

		start, end := item.Start, item.End
		if start < 0 || end <= start || end > len(full) || !utf8.ValidString(full[:start]) ||
			!utf8.ValidString(full[:end]) {
			start = 0
			end = len(full)
		}

		var annotation openai.ResponsesAnnotation
		annotation.Type = "url_citation"
		annotation.URL = item.URI
		annotation.Title = item.Title
		if annotation.Title == "" {
			annotation.Title = link.Host
		}

		annotation.StartIndex = new(utf8.RuneCountInString(full[:start]))
		annotation.EndIndex = new(utf8.RuneCountInString(full[:end]))
		if err = writer.WriteEvent(render.Reference{Annotation: annotation}); err != nil {
			return geminiStreamError(ctx, "write source", err)
		}
	}

	return nil
}

// WriteGenerated saves media and emits its download link and file ID.
//
// Both Antigravity transports use the same authenticated file store.
//
// Results:
//   - error: missing storage, malformed media, or a failed write.
func WriteGenerated(
	ctx context.Context,
	writer provider.EventWriter,
	answer *strings.Builder,
	mediaType string,
	data string,
) error {
	store, ok := files.OutputStore(ctx)
	if !ok {
		return errOutputStore
	}

	kind, _, err := mime.ParseMediaType(mediaType)
	if err != nil || data == "" {
		return errMediaPayload
	}

	extension := ".bin"
	if extensions, lookupErr := mime.ExtensionsByType(kind); lookupErr == nil &&
		len(extensions) > 0 {
		extension = extensions[0]
	}

	upload := files.Upload{
		Filename: "generated" + extension,
		MIMEType: kind,
		Purpose:  "assistants_output",
		TTL:      files.Retention,
	}
	file, err := store.Save(
		ctx,
		upload,
		base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)),
	)
	if err != nil {
		return geminiStreamError(ctx, "save generated media", err)
	}

	text := fmt.Sprintf("[%s](/v1/files/%s/content)", file.Filename, file.ID)
	var annotation openai.ResponsesAnnotation
	annotation.Type = "file_path"
	annotation.FileID = file.ID
	annotation.Index = new(utf8.RuneCountInString(answer.String()))
	answer.WriteString(text)
	if err = writer.WriteEvent(render.TextDelta{Text: text}); err != nil {
		return geminiStreamError(ctx, "write media link", err)
	}

	if err = writer.WriteEvent(render.Reference{Annotation: annotation}); err != nil {
		return geminiStreamError(ctx, "write attachment", err)
	}

	return nil
}
