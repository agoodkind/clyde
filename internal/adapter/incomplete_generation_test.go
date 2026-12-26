package adapter

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
)

const generationUsageOnly = `data: {"response":{"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}}` + "\n\n"

func TestAntigravityIncompleteGeneration(t *testing.T) {
	const partial = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"partial answer"}]}}]}}` + "\n\n"
	for _, upstream := range []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"usage only", generationUsageOnly},
		{"usage and done", generationUsageOnly + "data: [DONE]\n\n"},
		{"partial answer", partial + generationUsageOnly},
	} {
		for _, route := range []struct {
			path    string
			input   string
			failure string
			success string
		}{
			{
				"/v1/chat/completions",
				`"messages":[{"role":"user","content":"hello"}]`,
				`"error"`,
				`"finish_reason":"stop"`,
			},
			{
				"/v1/responses",
				`"input":"hello"`,
				"event: response.failed",
				"event: response.completed",
			},
		} {
			for _, stream := range []bool{false, true} {
				for _, listener := range []string{"openai", "cursor"} {
					name := fmt.Sprintf(
						"%s%s/%s/stream=%t",
						upstream.name,
						route.path,
						listener,
						stream,
					)
					t.Run(
						name,
						func(t *testing.T) {
							synctest.Test(
								t,
								func(t *testing.T) {
									attempts := 0
									server := newAntigravityGenerationFixture(
										t,
										http.HandlerFunc(
											func(w http.ResponseWriter, _ *http.Request) {
												attempts++
												_, _ = io.WriteString(w, upstream.body)
											},
										),
									)
									response := requestAntigravityGeneration(
										t,
										server,
										route.path,
										route.input,
										listener,
										stream,
									)
									body := response.Body.String()
									if stream && upstream.name == "partial answer" {
										if response.Code != http.StatusOK || !strings.Contains(
											body,
											"partial answer",
										) ||
											!strings.Contains(
												body,
												route.failure,
											) || strings.Contains(body, route.success) {
											t.Fatalf(
												"partial stream returned HTTP %d, %s",
												response.Code,
												body,
											)
										}
									} else {
										status := http.StatusBadGateway
										if listener == "cursor" {
											status = http.StatusBadRequest
										}
										if response.Code != status || strings.Contains(
											body,
											"partial answer",
										) {
											t.Fatalf(
												"incomplete generation returned HTTP %d, %s",
												response.Code,
												body,
											)
										}
									}
									if !strings.Contains(
										body,
										"stream ended before generation completed",
									) {
										t.Fatalf(
											"response omitted the incomplete generation error: %s",
											body,
										)
									}
									if upstream.name == "partial answer" && attempts != 1 {
										t.Fatalf(
											"retried a partial answer: %d generation attempts",
											attempts,
										)
									}
								},
							)
						},
					)
				}
			}
		}
	}
}

func TestAntigravityRetriesUsageOnlyBeforeSendingOutput(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			const answer = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"recovered answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":6,"totalTokenCount":7}}}` + "\n\n"
			attempts := 0
			server := newAntigravityGenerationFixture(
				t,
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					attempts++
					if attempts == 1 {
						_, _ = io.WriteString(w, generationUsageOnly)

						return
					}

					_, _ = io.WriteString(w, answer)
				}),
			)
			response := requestAntigravityGeneration(
				t,
				server,
				"/v1/responses",
				`"input":"hello"`,
				"openai",
				true,
			)
			body := response.Body.String()
			if attempts != 2 || response.Code != http.StatusOK || !strings.Contains(
				body,
				"recovered answer",
			) ||
				!strings.Contains(body, "event: response.completed") ||
				!strings.Contains(
					body,
					`"total_tokens":7`,
				) || strings.Contains(body, "event: response.failed") {
				t.Fatalf(
					"response after %d attempts returned HTTP %d, %s",
					attempts,
					response.Code,
					body,
				)
			}
		},
	)
}

func newAntigravityGenerationFixture(t *testing.T, generation http.Handler) *Server {
	t.Helper()
	server := newAntigravityRoutingServerAt(t, "https://localhost")
	server.httpClient.Transport = sdkTransport{handler: antigravityTestUpstreamHandler(generation)}
	if err := server.registerAntigravityProvider(t.Context()); err != nil {
		t.Fatal(err)
	}

	return server
}

func requestAntigravityGeneration(
	t *testing.T,
	server *Server,
	path string,
	input string,
	listener string,
	stream bool,
) *httptest.ResponseRecorder {
	t.Helper()
	payload := fmt.Sprintf(`{"model":"gemini-fixture",%s,"stream":%t}`, input, stream)
	ctx := context.WithValue(t.Context(), ingressLabelKey{}, listener)
	request := httptest.NewRequestWithContext(
		ctx,
		http.MethodPost,
		path,
		strings.NewReader(payload),
	)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.mux.ServeHTTP(response, request)

	return response
}
