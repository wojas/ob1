package probe

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// VaultName is the only vault that the probe touches.
	VaultName = "Test"
	// PathPrefix starts every path that the probe creates or deletes.
	PathPrefix = "ob1-probe-"
)

// limits are the hard limits of one run. Reaching one ends the run before the
// action that would go over it.
type limits struct {
	Connections int
	Messages    int   // JSON messages and binary pieces, pings included
	UploadBytes int64 // of encrypted file bodies
	Duration    time.Duration
}

var defaultLimits = limits{
	Connections: 8,
	Messages:    150,
	UploadBytes: 12 << 20,
	Duration:    25 * time.Minute,
}

// pace holds the waiting times of a run. Only tests change them.
type pace struct {
	Step      time.Duration // between two steps
	Reply     time.Duration // for connecting and for each reply
	Settle    time.Duration // for an event that may or may not come
	Abandon   time.Duration // after the upload that is broken off
	Keepalive time.Duration // look this often if a ping is needed, as the engine does
}

var defaultPace = pace{
	Step:      time.Second,
	Reply:     30 * time.Second,
	Settle:    5 * time.Second,
	Abandon:   5 * time.Second,
	Keepalive: 20 * time.Second,
}

func checkVaultName(name string) error {
	if name != VaultName {
		return fmt.Errorf("the vault is called %q; the probe only works on a vault called exactly %q", name, VaultName)
	}
	return nil
}

// checkPath refuses every path outside the part of the vault that belongs to the
// probe.
func checkPath(vaultPath string) error {
	if !strings.HasPrefix(vaultPath, PathPrefix) || path.Clean(vaultPath) != vaultPath || strings.Contains(vaultPath, `\`) {
		return fmt.Errorf("refusing to change %q: it is not a path of the probe", vaultPath)
	}
	return nil
}

// admit decides whether a message may be sent, counts it, and writes it to the
// transcript. Every message passes through here. It checks the paths in the
// encoded message itself, so nothing that builds a message can get around it.
func (p *prober) admit(c *conn, kind int, data []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	if !time.Now().Before(p.deadline) {
		return p.timeLimit()
	}

	var next outgoing
	switch kind {
	case websocket.TextMessage:
		if err := json.Unmarshal(data, &next); err != nil {
			return fmt.Errorf("encode message: %w", err)
		}
		if err := p.checkOutgoing(&next); err != nil {
			return err
		}
	case websocket.BinaryMessage:
		if !c.uploading {
			return errors.New("refusing to send a piece without an upload")
		}
		if p.totals.BytesSent+int64(len(data)) > p.limits.UploadBytes {
			return fmt.Errorf("limit reached: at most %d bytes of file bodies", p.limits.UploadBytes)
		}
	default:
		return fmt.Errorf("refusing to send a frame of type %d", kind)
	}
	if p.totals.MessagesSent >= p.limits.Messages {
		return fmt.Errorf("limit reached: at most %d messages", p.limits.Messages)
	}

	p.totals.MessagesSent++
	if kind == websocket.BinaryMessage {
		p.totals.BytesSent += int64(len(data))
		c.awaiting = true
		return p.transcript.binary(c.label, "sent", data)
	}
	if next.Op != "ping" {
		c.awaiting = true
		c.uploading = next.Op == "push" && !next.Folder && !next.Deleted
		c.downloading = next.Op == "pull"
	}
	if next.Op == "push" && !next.Deleted {
		p.remains[next.path] = next.Folder
	}
	return p.transcript.text(c.label, "sent", data)
}

type outgoing struct {
	Op          string  `json:"op"`
	Path        string  `json:"path"`
	RelatedPath *string `json:"relatedpath"`
	Folder      bool    `json:"folder"`
	Deleted     bool    `json:"deleted"`

	path string // decoded
}

func (p *prober) checkOutgoing(next *outgoing) error {
	switch next.Op {
	case "init", "ping", "pull", "history":
		return nil
	case "push":
	default:
		return fmt.Errorf("refusing to send the operation %q", next.Op)
	}
	encoded := []string{next.Path}
	if next.RelatedPath != nil {
		encoded = append(encoded, *next.RelatedPath)
	}
	for i, text := range encoded {
		decoded, err := p.codec.DecodePath(text)
		if err != nil {
			return fmt.Errorf("refusing to send a push with an unreadable path: %w", err)
		}
		if err := checkPath(decoded); err != nil {
			return err
		}
		if i == 0 {
			next.path = decoded
		}
	}
	return nil
}

func (p *prober) timeLimit() error {
	return fmt.Errorf("limit reached: at most %s of run time", p.limits.Duration)
}
