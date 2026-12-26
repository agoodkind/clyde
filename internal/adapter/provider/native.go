package provider

import (
	"net/http"

	"goodkind.io/clyde/internal/adapter/resolver"
)

// NativeRequest includes the original wire bytes and the selected model.
// The provider can reuse the wire body when it does not need to rewrite it.
type NativeRequest struct {
	Header       http.Header
	Wire         []byte
	Decoded      []byte
	Resolved     *resolver.ResolvedRequest
	DisableStore bool
}

// NativeResponse provides the reply for the duration of delivery.
type NativeResponse struct {
	HTTP    *http.Response
	Stream  bool
	Failure func(snippet string) error
}
