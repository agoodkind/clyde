package openaiimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (transport transportFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

const (
	testID       = "resp_123"
	testResponse = `{"object":"response","model":"gpt-test","id":"resp_123","status":"completed","instructions":"Keep it short","previous_response_id":"resp_before","output":[{"type":"message","id":"msg_output","content":[{"type":"output_text","text":"42"}]},{"type":"reasoning","encrypted_content":"opaque"}],"usage":{"total_tokens":12}}`
	testPage     = `{"object":"list","has_more":true,"first_id":"msg_a","last_id":"msg_a","data":[{"type":"message","id":"msg_a","role":"user","content":[{"type":"input_file","file_id":"file-source"}]}]}`
)

func fixture(body string) *http.Response {
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        make(http.Header),
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func TestRetrieveReadsAllInputItems(t *testing.T) {
	key := uuid.NewString()
	requests := 0
	client := NewClient(
		key,
		transportFunc(func(request *http.Request) (*http.Response, error) {
			requests++
			if request.Method != http.MethodGet || request.URL.Scheme != "https" ||
				request.URL.Host != "api.openai.com" ||
				request.Header.Get("Authorization") != "Bearer "+key {
				t.Fatal("unexpected OpenAI destination or authorization")
			}

			if _, ok := request.Context().Deadline(); !ok {
				t.Fatal("request lacks a deadline")
			}

			query := request.URL.Query()
			if len(query["include[]"]) != 2 ||
				!slices.Contains(query["include[]"], "message.input_image.image_url") ||
				!slices.Contains(query["include[]"], "reasoning.encrypted_content") {
				t.Fatal("missing image or reasoning detail")
			}

			if requests == 1 {
				if request.URL.Path != "/v1/responses/resp_123" {
					t.Fatalf("response path %q", request.URL.Path)
				}

				return fixture(testResponse), nil
			}

			if request.URL.Path != "/v1/responses/resp_123/input_items" ||
				query.Get("order") != "asc" ||
				query.Get("limit") != "100" {
				t.Fatal("input query did not request chronological pages of 100 items")
			}

			if requests == 2 && !query.Has("after") {
				return fixture(testPage), nil
			}

			if requests != 3 || query.Get("after") != "msg_a" {
				t.Fatal("unexpected input cursor")
			}

			return fixture(
				`{"object":"list","first_id":"fc_b","last_id":"fo_c","has_more":false,"data":[{"type":"function_call","id":"fc_b","call_id":"call_1"},{"type":"function_call_output","id":"fo_c","call_id":"call_1","output":"42"}]}`,
			), nil
		}),
	)

	got, err := client.Retrieve(t.Context(), testID)
	if err != nil {
		t.Fatal(err)
	}

	if requests != 3 || got.ID != testID || got.Model != "gpt-test" ||
		got.PreviousResponseID != "resp_before" ||
		string(got.Instructions) != `"Keep it short"` ||
		string(got.Output) != testResponse {
		t.Fatal("the import changed the original response or its metadata")
	}

	const want = `[{"type":"message","id":"msg_a","role":"user","content":[{"type":"input_file","file_id":"file-source"}]},{"type":"function_call","id":"fc_b","call_id":"call_1"},{"type":"function_call_output","id":"fo_c","call_id":"call_1","output":"42"}]`
	if string(got.Input) != want {
		t.Fatalf("input items changed order or lost fields: %s", got.Input)
	}
}

func TestRetrieveHistoryStopsAtCyclesAndTurnLimit(t *testing.T) {
	for _, test := range []struct {
		name      string
		cycle     bool
		wantTurns int
		wantError error
	}{
		{"cyclic history", true, 2, ErrInvalidResponse},
		{"turn limit", false, maxResponseTurns, ErrLimit},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				turns := 0
				pages := 0
				transport := transportFunc(func(request *http.Request) (*http.Response, error) {
					if strings.HasSuffix(request.URL.Path, "/input_items") {
						pages++

						return fixture(
							`{"object":"list","has_more":false,"first_id":null,"last_id":null,"data":[]}`,
						), nil
					}

					id := strings.TrimPrefix(request.URL.Path, "/v1/responses/")
					turns++
					previous := "resp_" + strconv.Itoa(turns+1)
					if test.cycle && turns == 2 {
						previous = "resp_1"
					}

					body := fmt.Sprintf(
						`{"object":"response","model":"gpt-test","id":%q,"status":"completed","previous_response_id":%q,"output":[]}`,
						id,
						previous,
					)

					return fixture(body), nil
				})
				client := NewClient(uuid.NewString(), transport)
				result, err := client.RetrieveHistory(t.Context(), "resp_1")
				if !errors.Is(err, test.wantError) || turns != test.wantTurns ||
					pages != test.wantTurns || result.ID != "" {
					t.Fatalf("turns=%d pages=%d result=%+v error=%v", turns, pages, result, err)
				}
			},
		)
	}
}

func TestRetrieveRejectsUnusableHistory(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
		page     string
		want     error
	}{
		{
			"wrong id",
			strings.Replace(testResponse, testID, "resp_other", 1),
			"",
			ErrInvalidResponse,
		},
		{
			"incomplete",
			strings.Replace(testResponse, "completed", "incomplete", 1),
			"",
			ErrIncomplete,
		},
		{"truncated response", testResponse + "{", "", ErrInvalidResponse},
		{
			"self reference",
			strings.Replace(testResponse, "resp_before", testID, 1),
			"",
			ErrInvalidResponse,
		},
		{"missing input", testResponse, `{"object":"list","has_more":false}`, ErrInvalidResponse},
		{
			"missing continuation flag",
			testResponse,
			`{"object":"list","data":[]}`,
			ErrInvalidResponse,
		},
		{
			"empty intermediate page",
			testResponse,
			`{"object":"list","data":[],"has_more":true}`,
			ErrInvalidResponse,
		},
		{"repeating page", testResponse, testPage, ErrInvalidResponse},
		{
			"wrong cursor",
			testResponse,
			strings.Replace(testPage, "last_id\":\"msg_a", "last_id\":\"msg_b", 1),
			ErrInvalidResponse,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				calls := 0
				client := NewClient(
					uuid.NewString(),
					transportFunc(func(*http.Request) (*http.Response, error) {
						calls++
						if calls == 1 {
							return fixture(tc.response), nil
						}

						if tc.page == "" || calls > 3 {
							t.Fatal("requested another page after an invalid response")
						}

						return fixture(tc.page), nil
					}),
				)
				got, err := client.Retrieve(t.Context(), testID)
				if !errors.Is(
					err,
					tc.want,
				) || got.ID != "" || got.Input != nil || got.Output != nil {
					t.Fatalf("unexpected partial history or failure: %v", err)
				}
			},
		)
	}
}

func TestRetrieveRejectsLocalIDsAndMissingCredentials(t *testing.T) {
	transport := transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("attempted an external call")

		return nil, nil
	})

	for _, id := range []string{
		"resp_",
		"resp_clyde_example",
		"../files",
		"resp_a/?page",
		"resp_foo%2fbar",
		"resp_" + strings.Repeat("a", 251),
	} {
		if _, err := NewClient(uuid.NewString(), transport).Retrieve(t.Context(), id); !errors.Is(
			err,
			ErrInvalidID,
		) {
			t.Fatalf("identifier returned %v", err)
		}
	}

	if _, err := NewClient("", transport).Retrieve(t.Context(), testID); !errors.Is(
		err,
		ErrCredentials,
	) {
		t.Fatalf("missing key returned %v", err)
	}
}

func TestRetrieveDoesNotFollowRedirectsOrExposeErrors(t *testing.T) {
	for _, status := range []int{
		http.StatusFound,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusTooManyRequests,
	} {
		t.Run(
			strconv.Itoa(status),
			func(t *testing.T) {
				calls := 0
				client := NewClient(
					uuid.NewString(),
					transportFunc(func(*http.Request) (*http.Response, error) {
						calls++
						if calls == 1 {
							return fixture(testResponse), nil
						}

						if calls == 2 {
							return fixture(testPage), nil
						}

						if calls != 3 {
							t.Fatal("followed a redirect")
						}

						response := fixture("private response")
						response.Header.Set("Location", "https://example.invalid/")
						response.StatusCode = status

						return response, nil
					}),
				)
				got, err := client.Retrieve(t.Context(), testID)
				var failure *HTTPError
				if !errors.As(err, &failure) || failure.StatusCode != status ||
					strings.Contains(err.Error(), "private") ||
					got.Output != nil ||
					got.Input != nil {
					t.Fatalf("unexpected history or status: %v", err)
				}
			},
		)
	}
}

func TestRetrieveBoundsAndCancellation(t *testing.T) {
	page := 0
	client := NewClient(
		uuid.NewString(),
		transportFunc(func(*http.Request) (*http.Response, error) {
			page++
			if page == 1 {
				return fixture(testResponse), nil
			}

			if page > maxPages+1 {
				t.Fatal("too many requests")
			}

			return fixture(strings.ReplaceAll(testPage, "msg_a", "msg_"+strconv.Itoa(page))), nil
		}),
	)
	if _, err := client.Retrieve(t.Context(), testID); !errors.Is(err, ErrLimit) ||
		page != maxPages+1 {
		t.Fatalf("unbounded page count %d: %v", page, err)
	}

	client = NewClient(
		uuid.NewString(),
		transportFunc(func(*http.Request) (*http.Response, error) {
			response := fixture(testResponse)
			response.ContentLength = -1

			return response, nil
		}),
	)
	remaining := int64(len(testResponse) - 1)
	if _, err := client.fetch(t.Context(), testID, nil, &remaining); !errors.Is(err, ErrLimit) {
		t.Fatalf("over-budget chunked body returned %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.Retrieve(ctx, testID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled retrieval returned %v", err)
	}
}

func TestRetrieveEmptyInput(t *testing.T) {
	client := NewClient(
		uuid.NewString(),
		transportFunc(func(request *http.Request) (*http.Response, error) {
			if strings.HasSuffix(request.URL.Path, "/input_items") {
				return fixture(
					`{"object":"list","data":[],"first_id":null,"last_id":null,"has_more":false}`,
				), nil
			}

			return fixture(testResponse), nil
		}),
	)
	got, err := client.Retrieve(t.Context(), testID)
	if err != nil || !json.Valid(got.Input) || string(got.Input) != "[]" {
		t.Fatalf("empty input: %s %v", got.Input, err)
	}
}
