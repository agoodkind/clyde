package files_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/files"
)

type fileTransport func(*http.Request) (*http.Response, error)

func (send fileTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return send(request)
}

func TestResolveOpenAIFile(t *testing.T) {
	var requests []string
	httpClient := &http.Client{
		Transport: fileTransport(func(req *http.Request) (*http.Response, error) {
			requests = append(requests, req.URL.Path)
			if req.URL.Host != "api.openai.com" ||
				req.Header.Get("Authorization") != "Bearer fixture" {
				t.Fatalf("unexpected destination or authorization on %s", req.URL.Path)
			}

			response := &http.Response{
				StatusCode:    200,
				Header:        make(http.Header),
				ContentLength: -1,
			}
			switch req.URL.Path {
			case "/v1/files/file-existing":
				response.Body = io.NopCloser(
					strings.NewReader(
						`{"id":"file-existing","object":"file","bytes":3,"filename":"report.pdf","purpose":"user_data"}`,
					),
				)
			case "/v1/files/file-existing/content":
				response.Body = io.NopCloser(strings.NewReader("PDF"))
				response.ContentLength = 3
			default:
				t.Fatalf("unexpected request %s", req.URL.Path)
			}

			return response, nil
		}),
	}
	store := files.Store{Dir: t.TempDir()}.WithOpenAI("fixture", httpClient)
	file, stream, err := store.Resolve(t.Context(), "file-existing")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	got, err := io.ReadAll(stream)
	if err != nil || string(got) != "PDF" || len(requests) != 2 ||
		file.MIMEType != "application/pdf" {
		t.Fatalf(
			"unexpected download %q, metadata %+v, requests %v, error %v",
			got,
			file,
			requests,
			err,
		)
	}

	for _, id := range []string{"file-../other", "file-existing?key=bad", "https://example.org"} {
		if _, _, err := store.Resolve(t.Context(), id); err == nil {
			t.Fatalf("accepted invalid ID %q", id)
		}
	}

	if len(requests) != 2 {
		t.Fatalf("invalid IDs sent outbound requests: %v", requests)
	}
}
