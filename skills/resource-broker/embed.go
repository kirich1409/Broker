// Package skill provides the shipped instructions even in CLI-only installs.
package skill

import _ "embed"

//go:embed SKILL.md
var Markdown string
