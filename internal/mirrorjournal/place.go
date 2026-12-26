package mirrorjournal

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/wojas/ob1/internal/gitjournal"
	"github.com/wojas/ob1/internal/syncengine"
)

// checkPlace refuses a repository that something in ob1 could damage or put in
// the vault, and one whose worktree has the mirror or the credentials in it:
//
//   - The mirror folder and .ob1/api-cache are cleaned up by the sync engine. They
//     must not contain the repository, nor be in it.
//   - `ob1 pull --delete-unknown` deletes files in the vault directory, and `ob1
//     put` uploads them. Both leave .ob1 alone, so that is the only place for a
//     repository there. The vault directory must not be in a worktree of the
//     repository either.
//
// It looks at the folder of the repository, its git directory and its worktrees.
// An empty mirrorDir means the default, which is in .ob1/api-cache.
func checkPlace(repo string, vaultDir string, mirrorDir string) error {
	repo, err := resolve(repo)
	if err != nil {
		return err
	}
	if vaultDir, err = resolve(vaultDir); err != nil {
		return err
	}
	state, err := resolve(filepath.Join(vaultDir, ".ob1"))
	if err != nil {
		return err
	}
	cleaned := []struct{ name, dir string }{{"the cache of the API", filepath.Join(state, "api-cache")}}
	if mirrorDir != "" {
		if mirrorDir, err = resolve(mirrorDir); err != nil {
			return err
		}
		cleaned = append(cleaned, struct{ name, dir string }{"the mirror folder", mirrorDir})
	}

	for _, folder := range gitjournal.Folders(repo) {
		if folder, err = resolve(folder); err != nil {
			return err
		}
		what := "it"
		if folder != repo {
			what = "its folder " + folder
		}
		refuse := func(format string, args ...any) error {
			return fmt.Errorf("%s %s", what, fmt.Sprintf(format, args...))
		}
		if syncengine.Within(vaultDir, folder) {
			return refuse("contains the vault directory %s, or is the same", vaultDir)
		}
		for _, c := range cleaned {
			if syncengine.Within(folder, c.dir) {
				return refuse("is in %s %s, where ob1 removes what is not part of the vault", c.name, c.dir)
			}
			if syncengine.Within(c.dir, folder) {
				return refuse("contains %s %s", c.name, c.dir)
			}
		}
		if syncengine.Within(folder, vaultDir) && (!syncengine.Within(folder, state) || syncengine.Within(state, folder)) {
			return refuse("is in the vault directory %s, where other commands upload and delete files; use a path in .ob1, such as .ob1/journal.git, or one outside", vaultDir)
		}
	}
	return nil
}

// resolve returns the absolute path of name, without symbolic links as far as it
// exists.
func resolve(name string) (string, error) {
	name, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(name)
	if !errors.Is(err, fs.ErrNotExist) {
		return real, err
	}
	parent := filepath.Dir(name)
	if parent == name {
		return name, nil
	}
	if parent, err = resolve(parent); err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(name)), nil
}
