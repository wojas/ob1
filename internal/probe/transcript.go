package probe

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/wojas/ob1/internal/remotelist"
)

const redacted = "<redacted>"

// transcript writes one JSON line per frame, connect and close.
type transcript struct {
	out   io.Writer
	codec remotelist.Codec
	// secrets are the token and the key hash. They are left out wherever they
	// appear, also in a text of the server.
	secrets []string
}

type transcriptLine struct {
	Time    string      `json:"time"`
	Conn    string      `json:"conn"`
	Event   string      `json:"event,omitempty"` // connect or close
	Dir     string      `json:"dir,omitempty"`   // sent or received
	Message any         `json:"message,omitempty"`
	Binary  *binaryInfo `json:"binary,omitempty"`
	Control string      `json:"control,omitempty"` // a websocket control frame
	Detail  string      `json:"detail,omitempty"`
}

type binaryInfo struct {
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

func (t *transcript) write(line transcriptLine) error {
	line.Time = time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	line.Detail = t.hide(line.Detail)
	body, err := encodeJSON(line)
	if err == nil {
		_, err = t.out.Write(append(body, '\n'))
	}
	if err != nil {
		return fmt.Errorf("write transcript: %w", err)
	}
	return nil
}

func (t *transcript) text(conn string, dir string, data []byte) error {
	return t.write(transcriptLine{Conn: conn, Dir: dir, Message: t.readable(data)})
}

func (t *transcript) binary(conn string, dir string, data []byte) error {
	return t.write(transcriptLine{Conn: conn, Dir: dir, Binary: describeBinary(data)})
}

func describeBinary(data []byte) *binaryInfo {
	sum := sha256.Sum256(data)
	return &binaryInfo{Bytes: len(data), SHA256: hex.EncodeToString(sum[:])}
}

// readable returns a message without secrets and with the decrypted paths. A
// message that is not JSON becomes a string.
func (t *transcript) readable(data []byte) any {
	value, err := decodeJSON(data)
	if err != nil {
		return t.hide(string(data))
	}
	return t.convert(value)
}

func (t *transcript) convert(value any) any {
	switch value := value.(type) {
	case string:
		return t.hide(value)
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = t.convert(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(value))
		for name, item := range value {
			switch strings.ToLower(name) {
			case "token", "keyhash":
				out[name] = redacted
				continue
			case "path", "relatedpath":
				if encoded, _ := item.(string); encoded != "" {
					decoded, err := t.codec.DecodePath(encoded)
					if err != nil {
						decoded = "(cannot be decrypted)"
					}
					out[name+"_decrypted"] = t.hide(decoded)
				}
			}
			out[t.hide(name)] = t.convert(item)
		}
		return out
	}
	return value
}

func (t *transcript) hide(text string) string {
	for _, secret := range t.secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, redacted)
		}
	}
	return text
}

// decodeJSON keeps numbers as the server wrote them.
func decodeJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("more than one JSON value")
	}
	return value, nil
}

// encodeJSON keeps characters such as < readable.
func encodeJSON(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}
