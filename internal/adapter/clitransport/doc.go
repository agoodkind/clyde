// Package clitransport defines the provider-neutral boundary for executing
// adapter requests through a local provider CLI instead of calling a cloud
// HTTP endpoint directly.
//
// Provider packages (such as internal/adapter/antigravity/clidriver or future
// codex app-server drivers) implement Driver and own all vendor CLI protocol
// details. This package owns only neutral contracts, livetrack-supervised child
// process management, and the loopback HTTP MCP tool bridge.
package clitransport
