//go:build !unix

package syncengine

import "os"

// folderIDOf has no answer here, so that every start compares the contents of the
// mirror with the index instead.
func folderIDOf(os.FileInfo) *folderID { return nil }
