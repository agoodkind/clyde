package capture

import (
	"io"
	"net/http"
	"strings"
	"testing"

	sq "github.com/Masterminds/squirrel"
	"goodkind.io/gklog/correlation"
)

func TestStreamedJSONCapturePrefix(t *testing.T) {
	const prefix = `{"input":"echo"`
	for _, test := range []struct{ name, suffix, want string }{
		{"ordinary", `,"model":"x"}`, prefix},
		{"late credential", `,"password":"echo"}`, redactedValue},
		{"incomplete", `,"password":`, redactedValue},
		{"duplicate", `,"password":"echo","password":"other"}`, redactedValue},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				body := NewCappedBuffer(len(prefix))
				scan := scanJSONCapture(
					io.TeeReader(strings.NewReader(prefix+test.suffix), body),
					nil,
				)
				if got := string(scan.body(body, nil, false)); got != test.want {
					t.Fatalf("got %q, want %q", got, test.want)
				}
			},
		)
	}
}

func TestRawStreamedJSONCapture(t *testing.T) {
	const request = `{"text":"id-token: write"}`
	const response = `{"text":"token="}`
	const limit = len(request) - 1
	store := openTestStore(
		t,
		Config{Dir: t.TempDir(), RedactionDisabled: true, MaxBodyBytes: limit},
	)
	path := store.CurrentSegmentPath()
	exchange := Exchange{
		RequestHeaders:  http.Header{"Authorization": {"Bearer fixture"}},
		ResponseHeaders: http.Header{"Set-Cookie": {"example=fixture"}},
		ResponseBody:    []byte(response),
	}
	store.RecordStreamedJSON(correlation.Context{}, exchange, strings.NewReader(request), false)
	if err := store.Close(t.Context(), "read capture"); err != nil {
		t.Fatal(err)
	}

	db := openVerifier(t, path)
	query := sq.Select(
		"req_headers",
		"resp_headers",
		"req_bytes",
		"b.which",
		"b.data",
		"b.truncated",
	).
		From(
			"requests r",
		).Join(
		"bodies b ON b.request_row_id = r.id",
	).RunWith(
		db,
	)

	for side, want := range map[BodySide]string{
		BodyRequest:  request[:limit],
		BodyResponse: response,
	} {
		var headers, replyHeaders, body string
		var size int
		var truncated bool
		var which BodySide
		err := query.Where(sq.Eq{"b.which": side}).QueryRowContext(t.Context()).Scan(
			&headers,
			&replyHeaders,
			&size,
			&which,
			&body,
			&truncated,
		)
		if err != nil {
			t.Fatal(err)
		}

		if body != want || size != len(request) || truncated != (side == BodyRequest) {
			t.Fatalf("unexpected %s body or size metadata", side)
		}

		if strings.Contains(headers+replyHeaders, "fixture") {
			t.Fatal("capture retained a credential header")
		}
	}
}
