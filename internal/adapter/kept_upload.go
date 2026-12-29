package adapter

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
)

const (
	// uploadChunkBytes is the size of one memory block. A new block does not
	// copy the earlier ones.
	uploadChunkBytes = 256 << 10
	// uploadMemoryBytes is the largest upload that stays in memory. A coding
	// agent sends its complete conversation with each request. A file for each
	// request would write all these bytes to the drive.
	uploadMemoryBytes = 16 << 20
)

// uploadCopy stores the bytes of one upload. It uses memory up to a limit and
// moves the complete upload to a private file above that limit. One goroutine
// at a time can use it.
type uploadCopy struct {
	limit  int
	size   int
	chunks [][]byte
	// file is nil while the upload is in memory.
	file *os.File
}

func newUploadCopy(limit int) uploadCopy {
	return uploadCopy{limit: limit, size: 0, chunks: nil, file: nil}
}

// Write adds data to the copy.
//
// The first write above the memory limit moves the complete upload to a file.
// The caller can change data after the call.
//
// Example result for 5 bytes:
//
//	5, nil
func (upload *uploadCopy) Write(data []byte) (int, error) {
	if upload.file == nil && upload.size+len(data) > upload.limit {
		if err := upload.moveToFile(); err != nil {
			return 0, adapterErrInternal("write Responses capture", err)
		}
	}

	if upload.file != nil {
		count, err := upload.file.Write(data)
		if err != nil {
			return count, adapterErrInternal("write Responses capture", err)
		}

		return count, nil
	}

	for rest := data; len(rest) > 0; {
		last := len(upload.chunks) - 1
		if last < 0 || len(upload.chunks[last]) == cap(upload.chunks[last]) {
			upload.chunks = append(upload.chunks, make([]byte, 0, uploadChunkBytes))
			last++
		}

		chunk := upload.chunks[last]
		count := min(len(rest), cap(chunk)-len(chunk))
		upload.chunks[last] = append(chunk, rest[:count]...)
		rest = rest[count:]
	}

	upload.size += len(data)

	return len(data), nil
}

// Close releases the memory and the file.
//
// The file does not have a directory entry. The system deletes its content
// after this call.
//
// Example result for an upload in memory:
//
//	nil
func (upload *uploadCopy) Close() error {
	upload.chunks = nil
	if upload.file == nil {
		return nil
	}

	if err := upload.file.Close(); err != nil {
		slog.Warn("adapter.capture.file_close_failed", "err", err)

		return fmt.Errorf("close Responses capture: %w", err)
	}

	return nil
}

func (upload *uploadCopy) moveToFile() error {
	file, err := os.CreateTemp("", "clyde-responses-*")
	if err != nil {
		slog.Warn("adapter.capture.file_create_failed", "err", err)

		return fmt.Errorf("create Responses capture: %w", err)
	}

	// Only this open descriptor can read the private request after unlink.
	err = os.Remove(file.Name())
	if err == nil {
		_, err = io.Copy(file, upload.memory())
	}

	if err != nil {
		err = errors.Join(err, file.Close())
		slog.Warn("adapter.capture.file_fill_failed", "err", err)

		return fmt.Errorf("fill Responses capture: %w", err)
	}

	upload.file = file
	upload.chunks = nil

	return nil
}

func (upload *uploadCopy) memory() io.Reader {
	readers := make([]io.Reader, 0, len(upload.chunks))
	for _, chunk := range upload.chunks {
		readers = append(readers, bytes.NewReader(chunk))
	}

	return io.MultiReader(readers...)
}

// content returns the upload from its first byte. The caller must not write
// after this call.
func (upload *uploadCopy) content() (io.Reader, error) {
	if upload.file == nil {
		return upload.memory(), nil
	}

	if _, err := upload.file.Seek(0, io.SeekStart); err != nil {
		slog.Warn("adapter.capture.file_rewind_failed", "err", err)

		return nil, fmt.Errorf("rewind Responses capture: %w", err)
	}

	return upload.file, nil
}
