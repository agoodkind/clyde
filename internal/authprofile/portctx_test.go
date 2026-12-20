package authprofile_test

import (
	"context"
	"testing"

	"goodkind.io/clyde/internal/authprofile"
)

func TestIngressPortContextRoundTrip(t *testing.T) {
	t.Parallel()

	if port, ok := authprofile.IngressPortFromContext(context.Background()); ok || port != 0 {
		t.Fatalf("missing port = (%d, %v), want (0, false)", port, ok)
	}

	ctx := authprofile.WithIngressPort(context.Background(), 11436)
	port, ok := authprofile.IngressPortFromContext(ctx)
	if !ok || port != 11436 {
		t.Fatalf("IngressPortFromContext = (%d, %v), want (11436, true)", port, ok)
	}

	for _, invalid := range []int{-1, 0, 65536} {
		derived := authprofile.WithIngressPort(context.Background(), invalid)
		if got, present := authprofile.IngressPortFromContext(derived); present || got != 0 {
			t.Fatalf("WithIngressPort(%d) = (%d, %v), want (0, false)", invalid, got, present)
		}
	}
}
