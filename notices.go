// Package notices keeps the project license and third-party information available to standalone bundles.
package notices

import "embed"

//go:embed LICENSE THIRD_PARTY.md
var Files embed.FS
