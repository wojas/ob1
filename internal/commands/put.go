package commands

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/vaultstore"
)

func NewPutCommand(rt Runtime, debug *bool, noCache *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "put <file1> [file2] [...]",
		Short: "Upload local files into the vault",
		Long: strings.TrimSpace(`
Upload one or more local files into the remote vault.

Missing remote parent directories are created automatically. Directory inputs
are rejected: pass file paths only.

Paths must stay inside the current directory. Absolute paths, paths that leave
it, and paths with a ".ob1" segment in any letter case are skipped with a
warning. So are symbolic links and paths through one. Other dot paths such as
.obsidian/snippets/a.css are allowed.

Every uploaded piece must be acknowledged by the server. If it is not, the
command fails; the file may or may not be stored, so check with "ob1 status".

The command is refused, also with --dry-run, while "ob1 api" runs in this directory.
Make changes through the API then; GET /api explains how.
The API cannot start until the command is done, except on Windows.
`),
		Example: strings.TrimSpace(`
  ob1 put note.md
  ob1 put notes/todo.md assets/image.png
`),
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			letAPIStart, err := keepAPIOut("put", wouldChange, rt.IsDryRun())
			if err != nil {
				return err
			}
			defer letAPIStart()
			if err := rt.requireWritable("put"); err != nil {
				return err
			}

			logger := rt.NewLogger(*debug)

			userState, err := rt.Store.Load()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return errors.New("no local session found; login first")
				}

				return err
			}

			vaultState, err := vaultstore.NewInDir(".").Load()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return errors.New("no local vault config found; run `ob1 vault setup <id>` first")
				}

				return err
			}

			uploads := make([]remotelist.Upload, 0, len(args))
			for _, arg := range args {
				remotePath, ok := safeLocalFile(logger, arg)
				if !ok {
					info, err := os.Stat(arg)
					if err == nil && info.IsDir() {
						return fmt.Errorf("%s is a directory", arg)
					}
					continue
				}

				info, err := os.Stat(remotePath)
				if err != nil {
					return fmt.Errorf("stat %s: %w", remotePath, err)
				}
				if info.IsDir() {
					return fmt.Errorf("%s is a directory", remotePath)
				}

				body, err := os.ReadFile(remotePath)
				if err != nil {
					return fmt.Errorf("read %s: %w", remotePath, err)
				}

				uploads = append(uploads, remotelist.Upload{
					Path:  filepath.ToSlash(remotePath),
					Body:  body,
					MTime: info.ModTime().UnixMilli(),
				})
			}

			if len(uploads) == 0 {
				logger.Warn("no safe files to upload")
				return nil
			}

			cacheStore := remotelist.NewCacheStore(".")
			cached, err := loadRemoteCache(cacheStore, *noCache)
			if err != nil {
				return err
			}

			_, err = remotelist.PutFiles(cmd.Context(), logger, userState.Token, vaultState, uploads, cached, !*noCache)
			return err
		},
	}
}
