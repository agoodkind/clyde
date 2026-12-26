package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"goodkind.io/clyde/internal/adapter/files"
)

const (
	filesPath      = "/v1/files"
	fileFormMemory = 1 << 20
	filePageLimit  = 10000
)

type filePage struct {
	Object  string       `json:"object"`
	Data    []files.File `json:"data"`
	HasMore bool         `json:"has_more"`
	FirstID string       `json:"first_id,omitempty"`
	LastID  string       `json:"last_id,omitempty"`
}

type fileDeletion struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Deleted bool   `json:"deleted"`
}

func (s *Server) registerFileRoutes(mux *http.ServeMux) {
	mux.HandleFunc(filesPath, s.handle(adapterRouteOpenAI, s.requireStorageAuth(s.fileCollection)))
	mux.HandleFunc(
		filesPath+"/{id}",
		s.handle(adapterRouteOpenAI, s.requireStorageAuth(s.fileByID)),
	)
	mux.HandleFunc(
		filesPath+"/{id}/content",
		s.handle(adapterRouteOpenAI, s.requireStorageAuth(s.downloadFile)),
	)
}

func (s *Server) requireStorageAuth(next adapterHandler) adapterHandler {
	return s.auth(func(ctx context.Context, request *handlerCtx) error {
		if s.token == "" {
			return newAdapterError(
				adapterErrorAuthFailed,
				"configure an adapter token to use stored content",
			)
		}

		request.Writer.Header().Set("Cache-Control", "no-store")

		return next(ctx, request)
	})
}

func (s *Server) fileCollection(ctx context.Context, request *handlerCtx) error {
	switch request.Request.Method {
	case http.MethodPost:
		return s.uploadFile(ctx, request)
	case http.MethodGet:
		return s.listFiles(ctx, request)
	default:
		return newAdapterError(adapterErrorMethodNotAllowed, "GET or POST required")
	}
}

func (s *Server) uploadFile(ctx context.Context, request *handlerCtx) error {
	req := request.Request
	req.Body = http.MaxBytesReader(request.Writer, req.Body, files.MaxBytes+fileFormMemory)
	if err := req.ParseMultipartForm(fileFormMemory); err != nil {
		return adapterErrInvalidRequest(
			"send a multipart file and purpose within the upload limit",
			err,
		)
	}

	defer func() { _ = req.MultipartForm.RemoveAll() }()
	entries := req.MultipartForm.File["file"]
	if len(entries) != 1 || len(req.MultipartForm.File) != 1 {
		return adapterErrInvalidRequest("upload exactly one file", nil)
	}

	entry := entries[0]
	filename := filepath.Base(strings.ReplaceAll(entry.Filename, `\`, "/"))
	if filename == "." || filename == ".." || filename == "/" ||
		strings.ContainsAny(filename, "\r\n\x00") {
		return adapterErrInvalidRequest("supply a valid filename", nil)
	}

	mimeType, _, _ := mime.ParseMediaType(entry.Header.Get("Content-Type"))
	if mimeType == "" || mimeType == "application/octet-stream" {
		mimeType, _, _ = mime.ParseMediaType(mime.TypeByExtension(filepath.Ext(filename)))
	}

	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	upload := files.Upload{
		Filename: filename,
		MIMEType: mimeType,
		Purpose:  req.PostForm.Get("purpose"),
		TTL:      files.Retention,
	}
	purposes := []string{"user_data", "assistants", "fine-tune", "vision", "batch", "evals"}
	if !slices.Contains(purposes, upload.Purpose) {
		return adapterErrInvalidRequest("supply a supported file purpose", nil)
	}

	if req.PostForm.Has("expires_after[seconds]") || req.PostForm.Has("expires_after[anchor]") {
		seconds, err := strconv.Atoi(req.PostForm.Get("expires_after[seconds]"))
		if err != nil || req.PostForm.Get("expires_after[anchor]") != "created_at" ||
			seconds < 3600 ||
			seconds > 2592000 {
			return adapterErrInvalidRequest(
				"set expires_after to created_at and 3600 through 2592000 seconds",
				nil,
			)
		}

		upload.TTL = time.Duration(seconds) * time.Second
	}

	reader, err := entry.Open()
	if err != nil {
		return adapterErrInternal("read multipart upload", err)
	}
	defer reader.Close()

	file, err := s.deps.Files.Save(ctx, upload, reader)
	if err != nil {
		return fileError(err)
	}

	return writeFileResponse(request.Writer, file)
}

func (s *Server) listFiles(ctx context.Context, request *handlerCtx) error {
	params := request.Request.URL.Query()
	limit := filePageLimit
	if params.Has("limit") {
		number, err := strconv.Atoi(params.Get("limit"))
		if err != nil || number < 1 || number > filePageLimit {
			return adapterErrInvalidRequest("limit must be between 1 and 10000", nil)
		}

		limit = number
	}

	order := params.Get("order")
	if order != "" && order != "desc" && order != "asc" {
		return adapterErrInvalidRequest("order must be asc or desc", nil)
	}

	page, more, err := s.deps.Files.List(
		ctx,
		files.Query{
			Limit:     limit,
			After:     params.Get("after"),
			Purpose:   params.Get("purpose"),
			Ascending: order == "asc",
		},
	)
	if err != nil {
		return fileError(err)
	}

	result := filePage{Object: "list", Data: page, HasMore: more, FirstID: "", LastID: ""}
	if len(page) > 0 {
		result.FirstID = page[0].ID
		result.LastID = page[len(page)-1].ID
	}

	return writeFileResponse(request.Writer, result)
}

func (s *Server) fileByID(ctx context.Context, request *handlerCtx) error {
	fileID := request.Request.PathValue("id")
	switch request.Request.Method {
	case http.MethodGet:
		file, content, err := s.deps.Files.Resolve(ctx, fileID)
		if err != nil {
			return fileError(err)
		}
		defer content.Close()

		return writeFileResponse(request.Writer, file)
	case http.MethodDelete:
		if err := s.deps.Files.Delete(ctx, fileID); err != nil {
			return fileError(err)
		}

		return writeFileResponse(
			request.Writer,
			fileDeletion{ID: fileID, Object: "file", Deleted: true},
		)
	default:
		return newAdapterError(adapterErrorMethodNotAllowed, "GET or DELETE required")
	}
}

func (s *Server) downloadFile(ctx context.Context, request *handlerCtx) error {
	if request.Request.Method != http.MethodGet {
		return newAdapterError(adapterErrorMethodNotAllowed, "GET required")
	}

	file, content, err := s.deps.Files.Resolve(ctx, request.Request.PathValue("id"))
	if err != nil {
		return fileError(err)
	}
	defer content.Close()

	headers := request.Writer.Header()
	headers.Set(
		"Content-Disposition",
		mime.FormatMediaType("attachment", map[string]string{"filename": file.Filename}),
	)
	headers.Set("Content-Type", file.MIMEType)
	headers.Set("Content-Length", strconv.FormatInt(file.Bytes, 10))
	headers.Set("X-Content-Type-Options", "nosniff")
	if _, err = io.Copy(request.Writer, content); err != nil {
		return adapterErrInternal("download file", err)
	}

	return nil
}

func fileError(err error) *adapterError {
	switch {
	case errors.Is(err, files.ErrNotFound):
		failure := newAdapterError("file_not_found", files.ErrNotFound.Error())
		failure.HTTPStatus = http.StatusNotFound
		failure.Code = "file_not_found"
		failure.Param = "file_id"

		return failure
	case errors.Is(err, files.ErrSize),
		errors.Is(err, files.ErrInvalid),
		errors.Is(err, files.ErrCursor):
		return adapterErrInvalidRequest(err.Error(), err)
	default:
		return adapterErrInternal("adapter file storage failed", err)
	}
}

func writeFileResponse[T files.File | filePage | fileDeletion](
	writer http.ResponseWriter,
	payload T,
) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return adapterErrInternal("encode file response", err)
	}

	writeJSON(writer, body)

	return nil
}
