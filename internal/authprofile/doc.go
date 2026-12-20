// Package authprofile stores named provider login profiles with 0600 file
// permissions and dispatches per-request credentials by accepted adapter
// listener port.
//
// The package stays free of provider wire types and daemon dependencies so
// both the adapter boundary and provider auth managers can depend on it.
package authprofile
