package capture

import (
	"io"
	"strings"
	"testing"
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
