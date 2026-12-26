package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"goodkind.io/clyde/internal/adapter/content"
	"goodkind.io/clyde/internal/adapter/files"
)

// FileInput stores a file ID or inline data from a client.
type FileInput = content.FileInput

var (
	errAttachment = errors.New("provide exactly one file ID or valid inline file")
	errMediaType  = errors.New("unsupported file format for this model")
	errFileAccess = errors.New("file references require authenticated storage")
)

const chatFilePart = "file"

// AttachmentOptions lists supported file formats for one transport.
//
// Set Store only for an authenticated listener.
//
// Fields:
//   - Store resolves file IDs, including provider-backed IDs.
//   - AllowMedia permits audio and video files.
//   - AllowPDF permits PDF documents.
//   - AllowImages permits images.
type AttachmentOptions struct {
	Store       *files.Store
	AllowMedia  bool
	AllowPDF    bool
	AllowImages bool
}

// ResolveAttachments replaces file references with validated inline content.
//
// Leave ordinary messages intact to preserve replay metadata.
//
// Results:
//   - changed: true when at least one message contained a file.
//   - error: missing content or unsupported media.
func ResolveAttachments(
	ctx context.Context,
	messages []ChatMessage,
	options AttachmentOptions,
) (bool, error) {
	changed := false

	for index := range messages {
		message := &messages[index]
		trimmed := bytes.TrimSpace(message.Content)
		if len(trimmed) == 0 || trimmed[0] == '"' {
			continue
		}

		// Keep unknown non-file fields intact when rewriting a sibling part.
		var parts []json.RawMessage
		switch trimmed[0] {
		case '[':
			if json.Unmarshal(trimmed, &parts) != nil {
				return false, errAttachment
			}
		case '{':
			parts = []json.RawMessage{trimmed}
		default:
			continue
		}

		modified := false

		for position, raw := range parts {
			input, err := options.parseAttachment(raw)
			if err != nil {
				return false, err
			}

			if !input.present() {
				continue
			}

			if message.Role != string(content.RoleUser) {
				return false, errMediaType
			}

			replacement, err := options.resolve(ctx, input)
			if err != nil {
				return false, err
			}

			parts[position] = replacement
			modified = true
		}

		if modified {
			encoded, err := json.Marshal(parts)
			if err != nil {
				return false, errAttachment
			}

			message.Content = encoded
			changed = true
		}
	}

	return changed, nil
}

type incomingAttachment struct {
	FileInput

	Type  string         `json:"type"`
	File  *FileInput     `json:"file,omitempty"`
	Audio *AudioInputRef `json:"input_audio,omitempty"`
}

func (options AttachmentOptions) parseAttachment(raw json.RawMessage) (incomingAttachment, error) {
	var input incomingAttachment
	if json.Unmarshal(raw, &input) != nil {
		return input, errAttachment
	}

	if input.Type == string(openAIChatContentPartInputAudio) && options.AllowMedia {
		file, err := audioFile(input.Audio)
		if err != nil {
			return input, err
		}

		input.File = file
	}

	return input, nil
}

type audioFormat string

const (
	audioWAV audioFormat = "wav"
	audioMP3 audioFormat = "mp3"
)

func audioFile(audio *AudioInputRef) (*FileInput, error) {
	if audio == nil || audio.Data == "" {
		return nil, errAttachment
	}

	var mediaType string
	switch audioFormat(audio.Format) {
	case audioWAV:
		mediaType = "audio/wav"
	case audioMP3:
		mediaType = "audio/mpeg"
	default:
		return nil, errMediaType
	}

	var file FileInput
	file.Filename = "audio." + audio.Format
	file.FileData = "data:" + mediaType + ";base64," + audio.Data

	return &file, nil
}

func (part incomingAttachment) present() bool {
	return part.Type == chatFilePart || part.Type == "input_file" || part.FileID != "" ||
		part.File != nil ||
		part.FileData != "" ||
		part.FileURL != ""
}

func (options AttachmentOptions) resolve(
	ctx context.Context,
	part incomingAttachment,
) (json.RawMessage, error) {
	input := part.FileInput
	if part.File != nil {
		if input.FileData != "" || input.FileID != "" || input.FileURL != "" {
			return nil, errAttachment
		}

		input = *part.File
	}

	if input.FileURL != "" || (input.FileData != "") == (input.FileID != "") {
		return nil, errAttachment
	}

	name, mediaType, payload, err := options.bytes(ctx, input)
	if err != nil {
		return nil, err
	}

	if len(payload) == 0 || len(payload) > files.MaxBytes {
		return nil, files.ErrSize
	}

	if mediaType == "" || mediaType == "application/octet-stream" {
		mediaType = mime.TypeByExtension(filepath.Ext(name))
	}

	mediaType, _, err = mime.ParseMediaType(mediaType)
	if err != nil {
		return nil, errMediaType
	}

	return options.encode(
		name,
		mediaType,
		payload,
		part.Type == "input_image" || part.Type == "image_url",
	)
}

func decodeInline(input FileInput) (string, string, []byte, error) {
	mediaType, raw, valid := input.Inline()
	if !valid {
		if strings.Contains(input.FileData, ",") {
			return "", "", nil, errAttachment
		}

		raw = input.FileData
	}

	if len(raw) > base64.StdEncoding.EncodedLen(files.MaxBytes) {
		return "", "", nil, files.ErrSize
	}

	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return "", "", nil, errAttachment
	}

	return input.Filename, mediaType, decoded, nil
}

func (options AttachmentOptions) bytes(
	ctx context.Context,
	input FileInput,
) (string, string, []byte, error) {
	if input.FileID == "" {
		return decodeInline(input)
	}

	if options.Store == nil {
		return "", "", nil, errFileAccess
	}

	file, reader, err := options.Store.Resolve(ctx, input.FileID)
	if err != nil {
		slog.WarnContext(ctx, "adapter.files.resolve_failed", "error_type", fmt.Sprintf("%T", err))

		return "", "", nil, fmt.Errorf("resolve file reference: %w", err)
	}
	defer reader.Close()
	if file.Bytes > files.MaxBytes {
		return "", "", nil, files.ErrSize
	}

	payload, err := io.ReadAll(io.LimitReader(reader, files.MaxBytes+1))
	if err != nil || int64(len(payload)) != file.Bytes {
		return "", "", nil, errAttachment
	}

	return file.Filename, file.MIMEType, payload, nil
}

func (options AttachmentOptions) encode(
	name string,
	mediaType string,
	data []byte,
	imageOnly bool,
) (json.RawMessage, error) {
	isImage := strings.HasPrefix(mediaType, "image/")
	if imageOnly && !isImage {
		return nil, errMediaType
	}

	var part ContentPart
	switch {
	case isImage && options.AllowImages:
		part.Type = "image_url"
		part.ImageURL = &ImageURLPart{URL: dataURL(mediaType, data), Detail: ""}
	case strings.HasPrefix(mediaType, "text/") || mediaType == "application/json":
		if !utf8.Valid(data) {
			return nil, errAttachment
		}

		part.Type = "text"
		part.Text = string(data)
	case mediaType == "application/pdf" && options.AllowPDF,
		options.AllowMedia && (strings.HasPrefix(
			mediaType,
			"audio/",
		) || strings.HasPrefix(mediaType, "video/")):
		part.Type = chatFilePart
		part.File = &FileInput{
			Filename: name,
			FileData: dataURL(mediaType, data),
			FileID:   "",
			FileURL:  "",
		}
	default:
		return nil, errMediaType
	}

	encoded, err := json.Marshal(part)
	if err != nil {
		return nil, errAttachment
	}

	return encoded, nil
}

func dataURL(mediaType string, data []byte) string {
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// ContainsFile detects file references and inline attachments.
//
// Passthrough providers can forward inline content but cannot resolve IDs.
//
// Results:
//   - found: a content part supplied an identifier or requested inline data.
func ContainsFile(messages []ChatMessage, includeInline bool) bool {
	for _, message := range messages {
		if !bytes.Contains(message.Content, []byte(`"file_id"`)) &&
			(!includeInline || !bytes.Contains(message.Content, []byte(`"file"`))) {
			continue
		}

		parts, _ := NormalizeContent(message.Content)

		for _, part := range parts {
			if part.File != nil && (includeInline || part.File.FileID != "") {
				return true
			}
		}
	}

	return false
}
