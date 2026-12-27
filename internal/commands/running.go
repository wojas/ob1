package commands

import (
	"errors"
	"fmt"

	"github.com/wojas/ob1/internal/apiserver"
	"github.com/wojas/ob1/internal/filelock"
)

// keepAPIOut keeps a command from working behind the back of an `ob1 api` in the current
// directory. It fails if one runs, and none can start until the returned function is
// called. would says what the command would do. A dry run creates no lock file.
func keepAPIOut(command string, would string, dryRun bool) (func(), error) {
	lock, err := apiserver.KeepOut(".", dryRun)
	if errors.Is(err, filelock.ErrLocked) {
		return nil, fmt.Errorf("`ob1 api` is running in this directory, so `ob1 %s` is refused: it would %s. "+
			"Make changes through the API instead, which also serves the current files; GET /api explains how. "+
			"The operator can stop the API to use this command", command, would)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot make sure that no `ob1 api` runs in this directory: %w", err)
	}
	return func() { _ = lock.Unlock() }, nil
}

const (
	wouldChange = "change the vault without the version check of the API"
	wouldWrite  = "write files that the API does not keep up to date"
)
