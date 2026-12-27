package gitjournal

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// writeKey creates a private key file with mode 0600.
func writeKey(t *testing.T, passphrase string) (string, ssh.PublicKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(private, "")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "secret-name")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, must(ssh.NewPublicKey(public))(t)
}

// The mode of a file does not say there who can read it.
func TestLoadSSHKeyOnWindows(t *testing.T) {
	good, _ := writeKey(t, "")
	defer func(before string) { goos = before }(goos)
	goos = "windows"
	if key, err := LoadSSHKey(good); key != nil || err == nil || !strings.Contains(err.Error(), "not supported on Windows") || !strings.Contains(err.Error(), "ssh-agent") {
		t.Fatalf("%v", err)
	}
}

func TestLoadSSHKey(t *testing.T) {
	if goos == "windows" {
		t.Skip("not supported")
	}
	good, public := writeKey(t, "")
	for _, mode := range []os.FileMode{0o600, 0o400} {
		if err := os.Chmod(good, mode); err != nil {
			t.Fatal(err)
		}
		key, err := LoadSSHKey(good)
		if err != nil || !bytes.Equal(key.PublicKey().Marshal(), public.Marshal()) {
			t.Fatalf("mode %v: %v", mode, err)
		}
	}

	refused := func(path string, want string) {
		t.Helper()
		key, err := LoadSSHKey(path)
		if err == nil || key != nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("the error tells too much: %v", err)
		}
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o620, 0o644} {
		if err := os.Chmod(good, mode); err != nil {
			t.Fatal(err)
		}
		refused(good, "chmod 600")
	}
	encrypted, _ := writeKey(t, "x")
	refused(encrypted, "encrypted")
	dir := filepath.Dir(encrypted)
	refused(filepath.Join(dir, "missing"), "no such file")
	refused(dir, "not a regular file")
	for text, want := range map[string]string{
		"-----BEGIN ENCRYPTED PRIVATE KEY-----\nc2VjcmV0\n-----END ENCRYPTED PRIVATE KEY-----\n":                                         "encrypted",
		"-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,00\n\nc2VjcmV0\n-----END RSA PRIVATE KEY-----\n": "encrypted",
		string(ssh.MarshalAuthorizedKey(public)): "public key",
		"secret":                                 "no private key",
		"":                                       "no private key",
	} {
		path := filepath.Join(dir, "other")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		refused(path, want)
	}
}

func TestPushKeyNeedsSSH(t *testing.T) {
	if goos == "windows" {
		t.Skip("not supported")
	}
	path, _ := writeKey(t, "")
	key := must(LoadSSHKey(path))(t)
	for _, remote := range []string{"/some/path", "https://host.invalid/x"} {
		_, err := Open(Options{Path: filepath.Join(t.TempDir(), "repo"), Branch: testBranch, PushRemote: remote, PushKey: key})
		if !errors.Is(err, ErrInvalidOptions) || !strings.Contains(err.Error(), "not an ssh URL") {
			t.Errorf("%s: %v", remote, err)
		}
	}
}

// sshServer runs git-receive-pack on repo for whoever has the key client and is the user
// git. It returns its address and host key.
func sshServer(t *testing.T, repo string, client ssh.PublicKey) (string, ssh.PublicKey) {
	t.Helper()
	hostKeyFile, hostKey := writeKey(t, "")
	config := &ssh.ServerConfig{PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if conn.User() != "git" || !bytes.Equal(key.Marshal(), client.Marshal()) {
			return nil, errors.New("unknown key")
		}
		return nil, nil
	}}
	config.AddHostKey(must(LoadSSHKey(hostKeyFile))(t))
	l := must(net.Listen("tcp", "127.0.0.1:0"))(t)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go serveSSH(conn, config, repo)
		}
	}()
	return l.Addr().String(), hostKey
}

func serveSSH(conn net.Conn, config *ssh.ServerConfig, repo string) {
	defer conn.Close()
	_, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for request := range channels {
		channel, requests, err := request.Accept()
		if err != nil {
			return
		}
		for r := range requests {
			var command struct{ Text string }
			ok := r.Type == "exec" && ssh.Unmarshal(r.Payload, &command) == nil && command.Text == "git-receive-pack '/notes.git'"
			_ = r.Reply(ok, nil)
			if !ok {
				continue
			}
			cmd := exec.Command("git", "receive-pack", repo)
			cmd.Stdin, cmd.Stdout = channel, channel
			var status struct{ Code uint32 }
			if cmd.Run() != nil {
				status.Code = 1
			}
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(status))
			channel.Close()
		}
	}
}

func TestPushOverSSH(t *testing.T) {
	if goos == "windows" {
		t.Skip("not supported")
	}
	remote := bareRemote(t)
	keyFile, public := writeKey(t, "")
	otherFile, other := writeKey(t, "")
	addr, hostKey := sshServer(t, remote, public)

	// Nothing from the user who runs the test.
	before := gitssh.DefaultSSHConfig
	gitssh.DefaultSSHConfig = nil
	t.Cleanup(func() { gitssh.DefaultSSHConfig = before })
	t.Setenv("SSH_AUTH_SOCK", "")
	hosts := filepath.Join(t.TempDir(), "known_hosts")
	t.Setenv("SSH_KNOWN_HOSTS", hosts)
	know := func(key ssh.PublicKey) {
		t.Helper()
		if err := os.WriteFile(hosts, []byte(knownhosts.Line([]string{addr}, key)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var logs bytes.Buffer
	open := func(file string) *Journal {
		return openTest(t, Options{
			Path: filepath.Join(t.TempDir(), "repo"), PushRemote: "ssh://git@" + addr + "/notes.git", PushKey: must(LoadSSHKey(file))(t),
			PushInterval: 10 * time.Millisecond, PushMaxBackoff: 50 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		})
	}
	fails := func(j *Journal, want string) {
		t.Helper()
		waitFor(t, j, want, func(st Status) bool { return strings.Contains(st.PushError, want) && st.PushPending })
	}

	j := open(keyFile)
	must(j.Record(ctx, []Change{up("a", "1")}, ""))(t)
	// The help of `ob1 api` and doc/running-as-a-service.md have these texts.
	fails(j, "unable to find any valid known_hosts file")
	if err := os.WriteFile(hosts, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fails(j, "knownhosts: key is unknown")
	know(other)
	fails(j, "knownhosts: key mismatch")
	know(hostKey)
	waitFor(t, j, "push", pushed)
	wantContent(t, remote, map[string]string{"a": "1"})
	must(j.Record(ctx, []Change{up("a", "2")}, ""))(t)
	if err := j.Close(ctx); err != nil {
		t.Fatal(err)
	}
	wantContent(t, remote, map[string]string{"a": "2"})
	fsck(t, remote)

	j = open(otherFile)
	must(j.Record(ctx, []Change{up("a", "3")}, ""))(t)
	fails(j, "unable to authenticate")
	_ = j.Close(ctx) // ends the logging
	wantContent(t, remote, map[string]string{"a": "2"})
	if strings.Contains(logs.String(), "secret-name") || strings.Contains(logs.String(), "PRIVATE KEY") {
		t.Errorf("the log tells about the key: %s", logs.String())
	}
}
