package commands

import (
	"fmt"

	"github.com/wojas/ob1/internal/apiserver"
)

// refuseWhileAPIRuns keeps a command from working behind the back of an `ob1 api` in the
// current directory. would says what the command would do.
func refuseWhileAPIRuns(command string, would string) error {
	running, err := apiserver.Running(".")
	if err != nil {
		return fmt.Errorf("cannot find out whether `ob1 api` runs in this directory: %w", err)
	}
	if !running {
		return nil
	}
	return fmt.Errorf("`ob1 api` is running in this directory, so `ob1 %s` is refused: it would %s. "+
		"Make changes through the API instead, which also serves the current files; GET /api explains how. "+
		"The operator can stop the API to use this command", command, would)
}

const (
	wouldChange = "change the vault without the version check of the API"
	wouldWrite  = "write files that the API does not keep up to date"
)
