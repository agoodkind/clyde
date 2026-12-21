// Package modelfetch verifies pinned static embedding model files against
// manifest.json and downloads missing or mismatched files with bounded retries.
package modelfetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// ModelDirectory is the repository-relative directory that stores the
	// manifest and downloaded model artifacts.
	ModelDirectory = "internal/conversation/staticembed/model"

	manifestName             = "manifest.json"
	downloadTimeout          = 10 * time.Minute
	fileMode                 = 0o644
	defaultBaseURL           = "https://huggingface.co"
	maxDownloadRetries       = 4
	initialRetryDelay        = 1 * time.Second
	maxRetryDelay            = 60 * time.Second
	retryBackoffFactor       = 2
	maxRetryableServerStatus = 599
	maxRetryBodyDrainBytes   = 4096
)

// Fetcher configures manifest lookup, HTTP downloads, and retry timing for
// static embedding model preparation.
type Fetcher struct {
	Client     *http.Client
	Directory  string
	BaseURL    string
	MaxRetries int
	BaseDelay  time.Duration
	MaxDelay   time.Duration
	Now        func() time.Time
	Sleep      func(context.Context, time.Duration) error
}

type pinnedFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type manifest struct {
	Repository string       `json:"repository"`
	Revision   string       `json:"revision"`
	License    string       `json:"license"`
	Files      []pinnedFile `json:"files"`
}

type retryableHTTPError struct {
	statusCode int
	status     string
	retryAfter time.Duration
	hasHeader  bool
}

func (err *retryableHTTPError) Error() string {
	return "HTTP status " + err.status
}

var (
	// ErrHashMismatch reports a downloaded file whose SHA-256 digest differs
	// from the manifest.
	ErrHashMismatch = errors.New("SHA-256 does not match the manifest")
	// ErrInvalidManifest reports a manifest that omits required repository,
	// revision, or file entries.
	ErrInvalidManifest = errors.New(
		"the model manifest needs a repository, a revision, and at least one file",
	)
	// ErrUnexpectedHTTPStatus reports a non-retryable HTTP response status
	// returned while downloading a model file.
	ErrUnexpectedHTTPStatus = errors.New("unexpected HTTP status")
)

// DefaultFetcher returns a Fetcher configured for the pinned Hugging Face
// repository and ModelDirectory.
//
// Callers use it as a baseline and may override fields such as Directory,
// BaseURL, Client, Now, or Sleep in tests.
//
// Example:
//
//	modelFetcher := modelfetch.DefaultFetcher()
//	err := modelfetch.Run(ctx, modelFetcher)
func DefaultFetcher() Fetcher {
	return Fetcher{
		Client:     &http.Client{Timeout: downloadTimeout},
		Directory:  ModelDirectory,
		BaseURL:    defaultBaseURL,
		MaxRetries: maxDownloadRetries,
		BaseDelay:  initialRetryDelay,
		MaxDelay:   maxRetryDelay,
		Now:        time.Now,
		Sleep:      waitForRetry,
	}
}

// RunMain listens for termination signals, executes Run with DefaultFetcher,
// and returns a process exit code.
//
// Returns 0 when all pinned model files are verified locally, or 1 after
// logging the error that stopped preparation.
//
// Example:
//
//	code := modelfetch.RunMain()
//	os.Exit(code)
func RunMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := Run(ctx, DefaultFetcher())
	stop()
	if err != nil {
		slog.ErrorContext(
			ctx,
			"staticembed_model.failed",
			"component",
			"staticembed-model",
			"err",
			err,
		)

		return 1
	}

	return 0
}

// Run reads manifest.json from modelFetcher.Directory and ensures every pinned
// file exists locally with a matching SHA-256 digest.
//
// Valid local files are reused without making HTTP requests. Missing or
// mismatched files are downloaded to a temporary file, verified against the
// manifest digest, and renamed into place. Transient HTTP 429 and 5xx
// responses are retried up to modelFetcher.MaxRetries times, honoring
// Retry-After headers up to modelFetcher.MaxDelay before falling back to
// exponential backoff.
//
// Example:
//
//	err := modelfetch.Run(ctx, modelfetch.DefaultFetcher())
//	if err != nil {
//		return err
//	}
func Run(ctx context.Context, modelFetcher Fetcher) error {
	raw, err := os.ReadFile(filepath.Join(modelFetcher.Directory, manifestName))
	if err != nil {
		slog.ErrorContext(
			ctx,
			"staticembed_model.manifest_read_failed",
			"component",
			"staticembed-model",
			"err",
			err,
		)

		return fmt.Errorf("read the model manifest: %w", err)
	}

	var pinned manifest
	unmarshalErr := json.Unmarshal(raw, &pinned)
	if unmarshalErr != nil {
		slog.ErrorContext(
			ctx,
			"staticembed_model.manifest_parse_failed",
			"component",
			"staticembed-model",
			"err",
			unmarshalErr,
		)

		return fmt.Errorf("parse the model manifest: %w", unmarshalErr)
	}

	if pinned.Repository == "" || pinned.Revision == "" || len(pinned.Files) == 0 {
		return ErrInvalidManifest
	}

	for _, file := range pinned.Files {
		if err := ensureFile(ctx, modelFetcher, pinned, file); err != nil {
			return err
		}
	}

	return nil
}

func ensureFile(ctx context.Context, modelFetcher Fetcher, pinned manifest, file pinnedFile) error {
	path := filepath.Join(modelFetcher.Directory, file.Name)
	sum, err := fileSHA256(path)
	if err == nil && sum == file.SHA256 {
		slog.InfoContext(
			ctx,
			"staticembed_model.cached",
			"component",
			"staticembed-model",
			"file",
			file.Name,
		)

		return nil
	}

	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	baseURL := strings.TrimRight(modelFetcher.BaseURL, "/")
	url := fmt.Sprintf(
		"%s/%s/resolve/%s/%s",
		baseURL,
		pinned.Repository,
		pinned.Revision,
		file.Name,
	)
	slog.InfoContext(
		ctx,
		"staticembed_model.downloading",
		"component",
		"staticembed-model",
		"file",
		file.Name,
		"url",
		url,
	)
	temporary, err := download(ctx, modelFetcher, url, path)
	if err != nil {
		return err
	}

	defer func() { _ = os.Remove(temporary) }()
	downloaded, err := fileSHA256(temporary)
	if err != nil {
		return err
	}

	if downloaded != file.SHA256 {
		err := fmt.Errorf(
			"%s from %s: %w: got %s, want %s",
			file.Name,
			url,
			ErrHashMismatch,
			downloaded,
			file.SHA256,
		)
		slog.ErrorContext(
			ctx,
			"staticembed_model.hash_mismatch",
			"component",
			"staticembed-model",
			"err",
			err,
		)

		return err
	}

	if err := os.Chmod(temporary, fileMode); err != nil {
		slog.ErrorContext(
			ctx,
			"staticembed_model.chmod_failed",
			"component",
			"staticembed-model",
			"file",
			file.Name,
			"err",
			err,
		)

		return fmt.Errorf("set the mode of %s: %w", temporary, err)
	}

	if err := os.Rename(temporary, path); err != nil {
		slog.ErrorContext(
			ctx,
			"staticembed_model.rename_failed",
			"component",
			"staticembed-model",
			"file",
			file.Name,
			"err",
			err,
		)

		return fmt.Errorf("move %s into place: %w", file.Name, err)
	}

	return nil
}

func download(ctx context.Context, modelFetcher Fetcher, url string, path string) (string, error) {
	maxAttempts := modelFetcher.MaxRetries + 1
	for attempt := range maxAttempts {
		temporary, err := downloadAttempt(ctx, modelFetcher, url, path)
		if err == nil {
			return temporary, nil
		}

		var retryErr *retryableHTTPError
		if !errors.As(err, &retryErr) || attempt == modelFetcher.MaxRetries {
			return "", fmt.Errorf("download %s: %w", url, err)
		}

		delay := computeRetryDelay(modelFetcher, attempt, retryErr)
		slog.WarnContext(
			ctx,
			"staticembed_model.retrying",
			"component",
			"staticembed-model",
			"url",
			url,
			"attempt",
			attempt+1,
			"max_attempts",
			maxAttempts,
			"status",
			retryErr.statusCode,
			"delay",
			delay.String(),
		)
		if sleepErr := modelFetcher.Sleep(ctx, delay); sleepErr != nil {
			return "", fmt.Errorf("wait to retry download %s: %w", url, sleepErr)
		}
	}

	return "", fmt.Errorf("download %s: %w", url, ErrUnexpectedHTTPStatus)
}

func downloadAttempt(
	ctx context.Context,
	modelFetcher Fetcher,
	url string,
	path string,
) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"staticembed_model.request_failed",
			"component",
			"staticembed-model",
			"url",
			url,
			"err",
			err,
		)

		return "", fmt.Errorf("build the request: %w", err)
	}

	response, err := modelFetcher.Client.Do(request)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"staticembed_model.download_failed",
			"component",
			"staticembed-model",
			"url",
			url,
			"err",
			err,
		)

		return "", fmt.Errorf("perform the request: %w", err)
	}

	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxRetryBodyDrainBytes))
		if isRetryableStatus(response.StatusCode) {
			retryAfter, hasHeader := parseRetryAfter(
				response.Header.Get("Retry-After"),
				modelFetcher.Now(),
			)

			return "", &retryableHTTPError{
				statusCode: response.StatusCode,
				status:     response.Status,
				retryAfter: retryAfter,
				hasHeader:  hasHeader,
			}
		}

		return "", fmt.Errorf("%w: %s", ErrUnexpectedHTTPStatus, response.Status)
	}

	output, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".download-*")
	if err != nil {
		slog.ErrorContext(
			ctx,
			"staticembed_model.temp_failed",
			"component",
			"staticembed-model",
			"path",
			path,
			"err",
			err,
		)

		return "", fmt.Errorf("create a temporary file for %s: %w", path, err)
	}

	_, copyErr := io.Copy(output, response.Body)
	closeErr := output.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(output.Name())
		slog.ErrorContext(
			ctx,
			"staticembed_model.write_failed",
			"component",
			"staticembed-model",
			"url",
			url,
			"err",
			err,
		)

		return "", fmt.Errorf("write the download: %w", err)
	}

	return output.Name(), nil
}

func isRetryableStatus(statusCode int) bool {
	if statusCode == http.StatusTooManyRequests {
		return true
	}

	return statusCode >= http.StatusInternalServerError && statusCode <= maxRetryableServerStatus
}

func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}

	seconds, intErr := strconv.Atoi(trimmed)
	if intErr == nil {
		if seconds <= 0 {
			return 0, false
		}

		return time.Duration(seconds) * time.Second, true
	}

	parsed, timeErr := http.ParseTime(trimmed)
	if timeErr != nil {
		return 0, false
	}

	delay := parsed.Sub(now)
	if delay <= 0 {
		return 0, false
	}

	return delay, true
}

func computeRetryDelay(
	modelFetcher Fetcher,
	attempt int,
	retryErr *retryableHTTPError,
) time.Duration {
	if retryErr.hasHeader && retryErr.retryAfter > 0 {
		return min(retryErr.retryAfter, modelFetcher.MaxDelay)
	}

	delay := modelFetcher.BaseDelay

	for range attempt {
		if delay >= modelFetcher.MaxDelay/retryBackoffFactor {
			return modelFetcher.MaxDelay
		}

		delay *= retryBackoffFactor
	}

	return min(delay, modelFetcher.MaxDelay)
}

func waitForRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		slog.WarnContext(
			ctx,
			"staticembed_model.retry_wait_canceled",
			"component",
			"staticembed-model",
			"delay",
			delay.String(),
			"err",
			ctx.Err(),
		)

		return fmt.Errorf("wait for retry timer: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// A missing file triggers a download rather than a warning.
func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("open %s: %w", path, os.ErrNotExist)
	}

	if err != nil {
		slog.Warn(
			"staticembed_model.open_failed",
			"component",
			"staticembed-model",
			"path",
			path,
			"err",
			err,
		)

		return "", fmt.Errorf("open %s: %w", path, err)
	}

	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		slog.Warn(
			"staticembed_model.hash_read_failed",
			"component",
			"staticembed-model",
			"path",
			path,
			"err",
			err,
		)

		return "", fmt.Errorf("read %s: %w", path, err)
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}
