package cli_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"goodkind.io/clyde/internal/cli"
)

func TestFormatUserErrorStripsRawGRPCWireSyntax(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "nil error",
			err:  nil,
			want: "",
		},
		{
			name: "plain error unchanged",
			err:  errors.New("plain failure"),
			want: "plain failure",
		},
		{
			name: "direct grpc status error",
			err: status.Error(
				codes.FailedPrecondition,
				"search backend milvus: conversation_search_source_unavailable: conversation search is unavailable",
			),
			want: "search backend milvus: conversation_search_source_unavailable: conversation search is unavailable",
		},
		{
			name: "wrapped grpc status error keeps outer context",
			err: fmt.Errorf(
				"search conversations: %w",
				status.Error(
					codes.InvalidArgument,
					"conversation_search_source_refused: conversation search source refused the query",
				),
			),
			want: "search conversations: conversation_search_source_refused: conversation search source refused the query",
		},
		{
			name: "empty grpc status message uses plain code",
			err:  status.Error(codes.FailedPrecondition, ""),
			want: "precondition failed",
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				got := cli.FormatUserError(tc.err)
				if got != tc.want {
					t.Fatalf("FormatUserError() = %q, want %q", got, tc.want)
				}

				for _, forbidden := range []string{"rpc error:", "code = ", "desc = "} {
					if strings.Contains(got, forbidden) {
						t.Fatalf("FormatUserError() leaked %q in %q", forbidden, got)
					}
				}
			},
		)
	}
}
