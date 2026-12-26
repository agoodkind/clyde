package files

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

const (
	openAIFilesURL      = "https://api.openai.com/v1/files/"
	openAIFileTimeout   = time.Minute
	openAIMetadataLimit = 1 << 20
)

type openAIReader struct {
	key    string
	client *http.Client
}

// WithOpenAI enables authenticated downloads of existing OpenAI files.
//
// Clyde uses this key only at the OpenAI Files API and refuses redirects.
//
// Results:
//   - store: local storage with optional read access to OpenAI files.
func (store Store) WithOpenAI(key string, client *http.Client) Store {
	if key == "" {
		return store
	}

	var transport http.RoundTripper
	if client != nil {
		transport = client.Transport
	}

	store.openAI = &openAIReader{
		key: key,
		client: &http.Client{
			Transport: transport,
			Timeout:   openAIFileTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Jar: nil,
		},
	}

	return store
}

func validOpenAIFileID(id string) bool {
	return len(id) > len("file-") && len(id) <= 255 && strings.HasPrefix(id, "file-") &&
		strings.IndexFunc(
			id,
			func(char rune) bool {
				return char != '-' && char != '_' &&
					(char < '0' || char > '9') &&
					(char < 'a' || char > 'z') &&
					(char < 'A' || char > 'Z')
			},
		) < 0
}

func (reader *openAIReader) fetch(ctx context.Context, path string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, openAIFilesURL+path, nil)
	if err != nil {
		return nil, storageError(ctx, "create OpenAI file request", err)
	}

	request.Header.Set("Authorization", "Bearer "+reader.key)
	response, err := reader.client.Do(request)
	if err != nil {
		return nil, storageError(ctx, "download OpenAI file", err)
	}

	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()

		slog.WarnContext(ctx, "adapter.files.openai_rejected", "status", response.StatusCode)

		return nil, ErrNotFound
	}

	return response, nil
}

func (reader *openAIReader) resolve(
	ctx context.Context,
	fileID string,
) (File, io.ReadCloser, error) {
	var file File
	if !validOpenAIFileID(fileID) {
		return file, nil, ErrNotFound
	}

	meta, err := reader.fetch(ctx, fileID)
	if err != nil {
		return file, nil, err
	}
	defer meta.Body.Close()

	if err := json.NewDecoder(io.LimitReader(meta.Body, openAIMetadataLimit)).Decode(
		&file,
	); err != nil {
		return file, nil, storageError(ctx, "read OpenAI file metadata", err)
	}

	if file.ID != fileID {
		return file, nil, ErrNotFound
	}

	if file.Bytes <= 0 || file.Bytes > MaxBytes {
		return file, nil, ErrSize
	}

	download, err := reader.fetch(ctx, fileID+"/content")
	if err != nil {
		return file, nil, err
	}

	if download.ContentLength >= 0 && download.ContentLength != file.Bytes {
		_ = download.Body.Close()

		return file, nil, ErrSize
	}

	file.MIMEType, _, _ = mime.ParseMediaType(download.Header.Get("Content-Type"))
	if file.MIMEType == "" || file.MIMEType == "application/octet-stream" {
		file.MIMEType, _, _ = mime.ParseMediaType(mime.TypeByExtension(filepath.Ext(file.Filename)))
	}

	return file, &openAIFileContent{
		ReadCloser: download.Body,
		remaining:  file.Bytes,
	}, nil
}

type openAIFileContent struct {
	io.ReadCloser

	remaining int64
}

func (content *openAIFileContent) Read(buffer []byte) (int, error) {
	if len(buffer) == 0 {
		return 0, nil
	}

	if content.remaining == 0 {
		var extra [1]byte
		count, err := content.ReadCloser.Read(extra[:])
		if count > 0 {
			return 0, ErrSize
		}

		return 0, openAIReadError(err)
	}

	count, err := content.ReadCloser.Read(buffer[:min(int64(len(buffer)), content.remaining)])
	content.remaining -= int64(count)
	if errors.Is(err, io.EOF) && content.remaining > 0 {
		return count, io.ErrUnexpectedEOF
	}

	return count, openAIReadError(err)
}

func openAIReadError(err error) error {
	if err == nil || errors.Is(err, io.EOF) {
		return err
	}

	return storageError(context.Background(), "read OpenAI file content", err)
}
