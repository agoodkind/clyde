package antigravity

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

type streamTransport func(*http.Request) (*http.Response, error)

func (send streamTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	defer request.Body.Close()

	return send(request)
}

func testGeneration(ctx context.Context, transport streamTransport) (*http.Response, error) {
	client, err := NewClient(ClientOptions{
		BaseURL:    "https://localhost",
		HTTPClient: &http.Client{Timeout: 120 * time.Second, Transport: transport},
	})
	if err != nil {
		return nil, err
	}

	return client.Stream(ctx, "fixture-token", CodeAssistEnvelope{Model: "test"}, nil)
}

func streamPipe(ctx context.Context) (*io.PipeReader, *io.PipeWriter) {
	reader, writer := io.Pipe()
	context.AfterFunc(ctx, func() { _ = writer.CloseWithError(context.Cause(ctx)) })

	return reader, writer
}

func TestGenerationStreamActivity(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			send := func(req *http.Request) (*http.Response, error) {
				<-time.After(90 * time.Second)
				reader, writer := streamPipe(req.Context())
				go func() {
					defer writer.Close()

					for _, part := range []string{"data: ", "hello\n\n"} {
						select {
						case <-req.Context().Done():
							return
						case <-time.After(90 * time.Second):
						}

						if _, err := io.WriteString(writer, part); err != nil {
							return
						}
					}
				}()

				return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
			}
			response, err := testGeneration(t.Context(), send)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			data, err := io.ReadAll(response.Body)
			if err != nil || string(data) != "data: hello\n\n" {
				t.Fatalf("stream = %q, err = %v", data, err)
			}
		},
	)
}

func TestGenerationStreamStall(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			send := func(req *http.Request) (*http.Response, error) {
				reader, writer := streamPipe(req.Context())
				go func() {
					<-time.After(80 * time.Second)
					_, _ = io.WriteString(writer, "data: ")
				}()

				return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
			}
			response, err := testGeneration(t.Context(), send)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			start := time.Now()
			data, err := io.ReadAll(response.Body)
			elapsed := time.Since(start)
			if string(data) != "data: " || !errors.Is(err, errStreamIdle) ||
				elapsed != 200*time.Second {
				t.Fatalf("stream = %q after %v, err = %v", data, time.Since(start), err)
			}
		},
	)
}

func TestGenerationHeaderTimeout(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			start := time.Now()
			send := func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()

				return nil, context.Cause(req.Context())
			}
			_, err := testGeneration(t.Context(), send)
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 120*time.Second {
				t.Fatalf("header wait = %v, err = %v", time.Since(start), err)
			}
		},
	)
}

func TestGenerationCallerCancellation(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			send := func(req *http.Request) (*http.Response, error) {
				reader, _ := streamPipe(req.Context())

				return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
			}
			response, err := testGeneration(ctx, send)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			cancel()
			if _, err := io.ReadAll(response.Body); !errors.Is(err, context.Canceled) {
				t.Fatalf("read error = %v", err)
			}
		},
	)
}
