package adapter

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"
)

func TestUploadCopyReturnsWrittenBytes(t *testing.T) {
	t.Parallel()

	const limit = uploadChunkBytes + 100

	for name, test := range map[string]struct {
		sizes  []int
		inFile bool
	}{
		"empty":              {sizes: nil, inFile: false},
		"small writes":       {sizes: []int{1, 0, 30}, inFile: false},
		"across two chunks":  {sizes: []int{uploadChunkBytes - 1, 50}, inFile: false},
		"equal to the limit": {sizes: []int{limit}, inFile: false},
		"above the limit":    {sizes: []int{limit, 1, 500}, inFile: true},
		"one large write":    {sizes: []int{3 * uploadChunkBytes}, inFile: true},
	} {
		t.Run(
			name,
			func(t *testing.T) {
				t.Parallel()

				upload := newUploadCopy(limit)

				var want []byte

				for index, size := range test.sizes {
					data := bytes.Repeat([]byte{byte('a' + index)}, size)
					want = append(want, data...)

					if count, err := upload.Write(data); err != nil || count != size {
						t.Fatalf("write = %d, %v", count, err)
					}

					// The caller can reuse its buffer after a write.
					clear(data)
				}

				if inFile := upload.file != nil; inFile != test.inFile {
					t.Fatalf("upload in a file = %t, want %t", inFile, test.inFile)
				}

				if upload.file != nil {
					if _, err := os.Stat(upload.file.Name()); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("private file has a name: %v", err)
					}
				}

				reader, err := upload.content()
				if err != nil {
					t.Fatal(err)
				}

				got, err := io.ReadAll(reader)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("content has %d bytes, want %d: %v", len(got), len(want), err)
				}

				file := upload.file
				if err := upload.Close(); err != nil {
					t.Fatal(err)
				}

				if file != nil {
					if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
						t.Fatalf("file stays open: %v", err)
					}
				}
			},
		)
	}
}

func TestUploadCopyReportsFileFailure(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir()+"/absent")

	upload := newUploadCopy(1)
	if _, err := upload.Write([]byte("large")); err == nil {
		t.Fatal("write above the limit succeeded without a folder")
	}
}
