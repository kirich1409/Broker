// Package hooks provides the reviewed hook for opt-in client setup.
package hooks

import _ "embed"

//go:embed gradle_guard.py
var GradleGuard string
