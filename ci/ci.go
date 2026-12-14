// Package ci holds the pipelines' scripts (plan 0042 §5, §8): the forges'
// workflows and components run them from a checkout; reasonr-deploy
// restore and drill run restore.sh from the binary.
package ci

import _ "embed"

// Restore is restore.sh.
//
//go:embed restore.sh
var Restore string
