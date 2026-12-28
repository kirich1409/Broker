// Package version identifies the executable independently of the server.
// Only the archive builder sets both values through the linker.
package version

var (
	Name   = "dev"
	Commit = "unknown"
)
