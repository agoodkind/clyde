package content

import "strings"

// ReplayKind identifies a segment of an assistant reply.
type ReplayKind string

// ReplayKindThoughtSignature stores an opaque provider thought signature.
const ReplayKindThoughtSignature ReplayKind = "thought_signature"

// ReplayOrigin identifies the provider family that produced a reasoning block.
type ReplayOrigin string

// ReplayPart represents one ordered segment of an assistant reply.
type ReplayPart struct {
	Kind      ReplayKind   `json:"kind"`
	Body      string       `json:"body,omitempty"`
	Ref       string       `json:"ref,omitempty"`
	Encrypted string       `json:"encrypted,omitempty"`
	Signature string       `json:"signature,omitempty"`
	Origin    ReplayOrigin `json:"origin,omitempty"`
}

const encryptedReplayPrefix = "clyde:v1:"

// EncodeEncryptedReplay tags an opaque provider signature with its origin.
//
// Responses writers call this helper when returning encrypted reasoning so a
// later turn can identify which provider issued the signature and skip foreign
// blobs. An empty origin or signature returns an empty string.
//
// Example JSON field value returned for an Antigravity signature:
//
//	{"encrypted_content":"clyde:v1:antigravity:opaque-sig"}
//
// Results:
//   - encoded: origin-tagged replay token, or empty when inputs are empty.
func EncodeEncryptedReplay(origin ReplayOrigin, signature string) string {
	if origin == "" || signature == "" {
		return ""
	}

	return encryptedReplayPrefix + string(origin) + ":" + signature
}

// DecodeEncryptedReplay unpacks an origin-tagged signature from
// EncodeEncryptedReplay.
//
// Input decoders call this helper when reading Responses reasoning items.
// Blobs without the Clyde prefix or with an empty origin or signature return
// false so foreign encrypted reasoning stays untouched.
//
// Example JSON field value decoded by this helper:
//
//	{"encrypted_content":"clyde:v1:antigravity:opaque-sig"}
//
// Results:
//   - origin: provider family that issued the signature.
//   - signature: decoded opaque signature string.
//   - valid: true when encoded has the Clyde prefix and non-empty fields.
func DecodeEncryptedReplay(encoded string) (ReplayOrigin, string, bool) {
	rest, hasPrefix := strings.CutPrefix(encoded, encryptedReplayPrefix)
	if !hasPrefix {
		return "", "", false
	}

	origin, signature, hasColon := strings.Cut(rest, ":")
	if !hasColon || origin == "" || signature == "" {
		return "", "", false
	}

	return ReplayOrigin(origin), signature, true
}
