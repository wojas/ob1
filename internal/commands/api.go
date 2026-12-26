package commands

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/wojas/ob1/internal/apiserver"
	"github.com/wojas/ob1/internal/vaultstore"
)

func NewAPICommand(rt Runtime, debug *bool) *cobra.Command {
	var listenAddr string
	var allowNonLoopback bool

	cmd := &cobra.Command{
		Use:   "api --listen HOST:PORT",
		Short: "Run the authenticated local Safe Notes REST API",
		Long: strings.TrimSpace(`
Run a local REST API for safer agent access to vault files.

Every /api request requires Authorization: Bearer <token>. The token is stored
in .ob1/api-auth.json and generated once when missing. Agents should receive
the token from their operator or environment and must never read or modify
.ob1/ state directly.

The API keeps a complete local mirror synchronized with the remote vault while
running. Existing-file PUT and all DELETE requests require If-Match. The HTTP
ETag header is quoted as required by the RFC; JSON etag fields and X-Ob1-ETag
use the bare hash, and If-Match accepts either form. A PUT with If-Match on a
note that was deleted or renamed returns 412 instead of recreating it. A PUT with
"If-None-Match: *" only creates a file and returns 412 if it exists.

Startup waits until the mirror is complete, and fails if the sync server cannot
be reached or rejects the account token. Files that cannot be downloaded are
skipped and retried after 1 minute, doubling to 1 hour. While running, the API
uses one connection to the sync server. It reconnects after 2 seconds, doubling
to 60, with at most 12 connections in 10 minutes, also across restarts. Startup
waits when that limit is reached.

Without a connection, reads and searches continue from the mirror, while PUT and
DELETE return 503 with a Retry-After header. A file larger than the limit of the
sync server is refused with 413. If the connection breaks during an upload, the
result is 502 or 504 and the file may or may not be stored: GET it after the
reconnect before writing again.

Operator diagnostics are written as JSON lines under .ob1/api-cache/logs/.
These logs include paths, counts, sync decisions, and errors, but not bearer
tokens or file bodies.

Path constraints: paths are vault-relative slash paths. Absolute paths, "." and
".." segments, backslashes, empty interior segments, and NUL bytes are rejected.
Paths with a ".ob1" segment, in any letter case, are always rejected, also when
the remote vault contains them. Other dot paths such as .obsidian/plugins/ can
be read and written.

Ripgrep is exposed only as /api/ripgrep?q=... against the synchronized Markdown
mirror. Only safe query parameters are accepted; arbitrary command-line flags
are not.
`),
		Example: strings.TrimSpace(`
  ob1 api --listen 127.0.0.1:27123
  curl -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" http://127.0.0.1:27123/api
`),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if rt.IsDryRun() {
				return errors.New("--dry-run is not supported for api")
			}
			if err := validateListenAddress(listenAddr, allowNonLoopback); err != nil {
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

			auth, err := apiserver.LoadOrCreateAuth(".")
			if err != nil {
				return err
			}
			manager := apiserver.NewManager(".", logger, userState.Token, vaultState)
			if err := manager.Start(cmd.Context()); err != nil {
				return err
			}
			defer manager.Close()

			listener, err := (&net.ListenConfig{}).Listen(cmd.Context(), "tcp", listenAddr)
			if err != nil {
				return fmt.Errorf("listen on %s: %w", listenAddr, err)
			}
			defer listener.Close()

			server := &http.Server{
				Handler: apiserver.NewServer(auth.Token, manager, logger).Handler(),
			}
			go func() {
				<-cmd.Context().Done()
				_ = server.Shutdown(context.Background())
			}()

			logger.Info("api server listening", "addr", listener.Addr().String())
			if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&listenAddr, "listen", "", "explicit HOST:PORT to listen on; loopback is required unless --allow-non-loopback is set")
	cmd.Flags().BoolVar(&allowNonLoopback, "allow-non-loopback", false, "allow binding the API server to a non-loopback host")
	_ = cmd.MarkFlagRequired("listen")

	return cmd
}

func validateListenAddress(addr string, allowNonLoopback bool) error {
	if strings.TrimSpace(addr) == "" {
		return errors.New("--listen is required")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid --listen %q: expected HOST:PORT", addr)
	}
	if strings.TrimSpace(host) == "" {
		return errors.New("--listen host must be explicit; use 127.0.0.1:PORT or localhost:PORT")
	}
	if strings.TrimSpace(port) == "" {
		return errors.New("--listen port must be explicit")
	}
	if _, err := net.LookupPort("tcp", port); err != nil {
		return fmt.Errorf("invalid --listen port %q: %w", port, err)
	}
	if allowNonLoopback {
		return nil
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("--listen host %q is not loopback; use --allow-non-loopback to override", host)
}
