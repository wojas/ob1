//go:build !unix

package syncengine

import "testing"

func makeFIFO(t *testing.T, _ string) { t.Skip("no named pipes") }
