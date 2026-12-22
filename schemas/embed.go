// Package schemas exposes the stable CLI contract for offline consumers.
package schemas

import _ "embed"

//go:embed v1.json
var V1 []byte
