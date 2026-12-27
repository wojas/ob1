package gitjournal

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"runtime"

	"github.com/go-git/go-git/v5/plumbing/transport"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
)

// maxKeySize is far more than any private key needs.
const maxKeySize = 1 << 20

// goos is a variable for tests.
var goos = runtime.GOOS

// LoadSSHKey reads an unencrypted private key for Options.PushKey. It refuses a file whose
// mode lets anyone but its owner access it, which is also all that ssh looks at. On Windows
// it refuses every file, because the mode says nothing there. The errors have neither the path
// nor anything from the file.
func LoadSSHKey(path string) (ssh.Signer, error) {
	if goos == "windows" {
		return nil, errors.New("--git-ssh-key is not supported on Windows, because ob1 cannot check there who else can read the file; use an ssh-agent")
	}
	info, err := os.Stat(path) // first, because opening a named pipe blocks
	if err != nil {
		return nil, withoutPath(err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, withoutPath(err)
	}
	defer f.Close()
	if info, err = f.Stat(); err != nil {
		return nil, withoutPath(err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return nil, fmt.Errorf("its mode %04o lets other users access the private key; run chmod 600 on it", mode)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeySize))
	if err != nil {
		return nil, withoutPath(err)
	}
	key, err := ssh.ParsePrivateKey(data)
	var encrypted *ssh.PassphraseMissingError
	switch {
	case errors.As(err, &encrypted), err != nil && bytes.Contains(data, []byte("BEGIN ENCRYPTED PRIVATE KEY")):
		return nil, errors.New("the private key is encrypted, and ob1 cannot ask for a passphrase; use a key without one that is only for this repository, such as from: ssh-keygen -t ed25519 -N '' -f FILE")
	case err != nil:
		return nil, errors.New("it has no private key that ob1 can read; it must be in the format of OpenSSH or PEM, and not be the public key (.pub)")
	}
	return key, nil
}

func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// keyAuth logs in with key. Without a host key callback, go-git uses known_hosts.
func keyAuth(ep *transport.Endpoint, key ssh.Signer) (transport.AuthMethod, error) {
	if ep.Protocol != "ssh" {
		return nil, fmt.Errorf("%w: the ssh key has no effect, because the push remote is not an ssh URL", ErrInvalidOptions)
	}
	name := ep.User
	if name == "" { // the same as go-git does for an ssh-agent
		current, err := user.Current()
		if err != nil {
			return nil, fmt.Errorf("%w: the push remote has no user name: %w", ErrInvalidOptions, err)
		}
		name = current.Username
	}
	return &gitssh.PublicKeys{User: name, Signer: key}, nil
}
