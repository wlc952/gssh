// Package schemas exposes the stable CLI contract for offline consumers.
package schemas

import _ "embed"

//go:embed v2.json
var V2 []byte
