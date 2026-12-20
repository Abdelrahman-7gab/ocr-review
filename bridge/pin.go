//go:build pin

// Package pin only keeps Open Code Review in go.mod; build.sh compiles the bridge inside OCR's tree.
package pin

import _ "github.com/alibaba/open-code-review/cmd/opencodereview"
