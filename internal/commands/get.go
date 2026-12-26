package commands

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/wojas/ob1/internal/remotelist"
	"github.com/wojas/ob1/internal/vaultcrypto"
	"github.com/wojas/ob1/internal/vaultstore"
)

func NewGetCommand(rt Runtime, debug *bool, noCache *bool) *cobra.Command {
	var merge bool

	cmd := &cobra.Command{
		Use:   "get <file1> [file2] [fileN]",
		Short: "Fetch remote files into the current directory",
		Long: strings.TrimSpace(`
Fetch one or more remote files into the current directory.

A local file is only taken to be up to date if its contents have the hash in the
vault listing. If the vault has no hash of a file, the same size and modification
time have to do.

A download that fails, is incomplete, or does not match the hash in the vault
listing makes the command fail before any downloaded file is written.

Paths must stay inside the current directory. Absolute paths, paths that leave
it, and paths with a ".ob1" segment in any letter case are skipped with a
warning. So are paths that are a symbolic link here, or go through one. Other dot
paths such as .obsidian/snippets/a.css are allowed.

The command is refused, also with --dry-run, while "ob1 api" runs in this directory.
Read files through the API then; GET /api explains how.
The API cannot start until the command is done, except on Windows.
`),
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			letAPIStart, err := keepAPIOut("get", wouldWrite, rt.IsDryRun())
			if err != nil {
				return err
			}
			defer letAPIStart()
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

			cacheStore := remotelist.NewCacheStore(".")
			cached, err := loadRemoteCache(cacheStore, *noCache)
			if err != nil {
				return err
			}

			snapshot, err := remotelist.SyncEntries(cmd.Context(), logger, userState.Token, vaultState, cached, !*noCache)
			if err != nil {
				return err
			}

			if err := maybeSaveRemoteCache(cacheStore, cached, snapshot, effectiveNoCache(*noCache, rt.IsDryRun())); err != nil {
				return err
			}

			entriesByPath := make(map[string]remotelist.Entry, len(snapshot.Entries))
			for _, entry := range snapshot.Entries {
				entriesByPath[entry.Path] = entry
			}

			pathsToFetch := make([]string, 0, len(args))
			alreadyUpToDate := 0
			metadataUpdated := 0
			basesCopied := 0
			for _, arg := range args {
				targetPath, ok := safeLocalFile(logger, arg)
				if !ok {
					continue
				}

				entry, ok := entriesByPath[targetPath]
				if !ok {
					return fmt.Errorf("remote file %q not found", targetPath)
				}
				if entry.Folder {
					return fmt.Errorf("%q is a folder", targetPath)
				}

				upToDate, metadataOnly, err := localFileMatchesRemote(targetPath, entry, !rt.IsDryRun())
				if err != nil {
					return err
				}
				if upToDate {
					if merge && !rt.IsDryRun() && entry.Hash != "" {
						baseCopied, err := ensureMergeBaseFromLocal(targetPath, entry.Hash)
						if err != nil {
							return err
						}
						if baseCopied {
							basesCopied++
						}
					}
					if metadataOnly {
						metadataUpdated++
						if rt.IsDryRun() {
							logger.Debug("file metadata would be updated", "path", targetPath)
						} else {
							logger.Debug("updated file metadata", "path", targetPath)
						}
					} else {
						alreadyUpToDate++
						logger.Debug("file already up to date", "path", targetPath)
					}
					continue
				}

				if merge && entry.Hash != "" {
					baseBody, hasBase, err := readMergeBase(targetPath)
					if err != nil {
						return err
					}
					if hasBase && vaultcrypto.PlaintextHash(baseBody) == entry.Hash {
						logger.Info("keeping local changes", "path", targetPath)
						continue
					}
				}

				pathsToFetch = append(pathsToFetch, targetPath)
			}

			if len(pathsToFetch) == 0 {
				logLocalMatchSummary(logger, alreadyUpToDate, metadataUpdated, basesCopied)
				return nil
			}

			if rt.IsDryRun() {
				for _, path := range pathsToFetch {
					logger.Info("would fetch file", "path", path)
				}
				logLocalMatchSummary(logger, alreadyUpToDate, metadataUpdated, basesCopied)
				return nil
			}

			files, refreshed, err := remotelist.ReadFiles(cmd.Context(), logger, userState.Token, vaultState, pathsToFetch, &snapshot, true)
			if err != nil {
				return err
			}

			if err := maybeSaveRemoteCache(cacheStore, &snapshot, refreshed, effectiveNoCache(*noCache, rt.IsDryRun())); err != nil {
				return err
			}

			for _, file := range files {
				var status localFileWriteStatus
				var baseCopied bool
				if merge {
					status, baseCopied, err = writeMergedFile(logger, file.Entry.Path, file, nil)
				} else {
					status, err = writeLocalFile(file.Entry.Path, file)
				}
				if err != nil {
					return err
				}
				if baseCopied {
					basesCopied++
				}

				switch status {
				case localFileUnchanged:
					alreadyUpToDate++
					logger.Debug("file already up to date", "path", file.Entry.Path)
				case localFileMetadataOnly:
					metadataUpdated++
					logger.Debug("updated file metadata", "path", file.Entry.Path)
				case localFileKeptLocal:
					logger.Info("keeping local changes", "path", file.Entry.Path)
				case localFileMerged:
					logger.Info("merged file", "path", file.Entry.Path)
				case localFileConflict:
					logger.Warn("merged file contains conflicts", "path", file.Entry.Path)
				default:
					logger.Info("fetched file", "path", file.Entry.Path, "bytes", len(file.Body))
				}
			}

			logLocalMatchSummary(logger, alreadyUpToDate, metadataUpdated, basesCopied)

			return nil
		},
	}

	cmd.Flags().BoolVar(&merge, "merge", false, "three-way merge remote changes with local changes when possible")

	return cmd
}
