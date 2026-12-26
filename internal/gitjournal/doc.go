// Package gitjournal records the changes of a directory of files (the mirror of
// a vault) as commits on one branch of a local git repository.
//
// Commits are built directly from objects. There is no worktree, so the files
// are not checked out a second time, and in an existing non-bare repository the
// worktree, the index, HEAD, the config and all other branches stay untouched.
// The git binary is not needed, with one exception listed under "Pushing".
//
// # Branch
//
// The branch belongs to one Journal. It starts without a parent, only moves
// forward from the tip this Journal last saw, and is never merged or rewritten.
// If anything else moves it, ErrBranchMoved is returned until the branch is back
// at that tip or the repository is opened again. Open adopts the tip it finds,
// so a move made while no Journal was open is not noticed. But with Options.Last, it
// does not begin the branch again if that is missing, for example during a restore.
//
// A failed Record loses nothing but the commit: the next Reconcile picks up the
// content of the directory. Objects are synced to disk before the branch is
// moved, and the branch is moved by a rename, so after a crash it is at the old
// or at the new commit. A crash can leave unused objects behind.
//
// # Pushing
//
// With Options.PushRemote set, the branch is pushed in the background and never
// forced. What works:
//
//   - ssh, with the key in Options.PushKey, or else one held by a running ssh-agent
//     (SSH_AUTH_SOCK must be in the environment, which it often is not under
//     systemd), and a host key that is already in known_hosts. That is the file of
//     the user and /etc/ssh/ssh_known_hosts, or those in SSH_KNOWN_HOSTS. From
//     ~/.ssh/config only Hostname and Port are used: IdentityFile, ProxyJump and the
//     rest are ignored.
//   - Local paths and file:// URLs. go-git runs git-receive-pack for these, so
//     this case does need a git installation.
//   - http and https without authentication, or with the user name and password
//     or token written in the URL. The password is removed from the errors in
//     Status.
//
// What does not work: git credential helpers (including the macOS keychain),
// .netrc, and prompting for a password or passphrase.
//
// # Limits
//
//   - Every commit adds loose objects, one file each: one per changed file, one
//     per folder on the path to it, the top folder, and the commit. They are
//     never packed or removed here. A change to one small note three folders deep
//     costs 6 files of usually one 4 KB disk block each. A folder object holds
//     about 30 bytes plus the name for each entry and barely compresses: every
//     change in a folder of 3000 notes adds about 75 KB.
//   - Each object is synced to disk, which takes a few milliseconds. The first
//     Reconcile of thousands of files can therefore take half a minute.
//   - Running "git gc" by hand is safe, also while the Journal is in use, and
//     shrinks this a lot. The Journal itself never does it.
//   - A file is held in memory completely while it is recorded. An http(s) push
//     holds everything it sends in memory.
//   - File modes are always 0644. Symbolic links, empty folders and modification
//     times are not recorded.
//   - Repositories that use SHA-256 object names or reftable are refused.
package gitjournal
