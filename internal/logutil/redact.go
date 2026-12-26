package logutil

import (
	"encoding/json"
	"net/http"
	"strings"
)

const redacted = "[redacted]"

// secretNames are JSON fields and HTTP headers that carry credentials, in lower
// case.
var secretNames = map[string]bool{
	"token":               true,
	"authtoken":           true,
	"auth_token":          true,
	"password":            true,
	"mfa":                 true,
	"keyhash":             true,
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"set-cookie":          true,
}

// RedactJSON indents a JSON body for logging, with the values of credential
// fields replaced at any depth. A body that is not JSON is returned as is.
func RedactJSON(body []byte) string {
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return string(body)
	}
	redactValue(value)

	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return string(body)
	}
	return string(encoded)
}

func redactValue(value any) {
	switch value := value.(type) {
	case map[string]any:
		for key, item := range value {
			if secretNames[strings.ToLower(key)] {
				value[key] = redacted
				continue
			}
			redactValue(item)
		}
	case []any:
		for _, item := range value {
			redactValue(item)
		}
	}
}

// RedactHeader returns a copy of header for logging, without credentials.
func RedactHeader(header http.Header) http.Header {
	out := header.Clone()
	for name := range out {
		if secretNames[strings.ToLower(name)] {
			out[name] = []string{redacted}
		}
	}
	return out
}
