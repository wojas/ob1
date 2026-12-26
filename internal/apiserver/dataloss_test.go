package apiserver

import (
	"net/http"
	"strings"
	"testing"

	"github.com/wojas/ob1/internal/testserver"
)

func TestPutFailsWhenUploadPieceIsNotAcknowledged(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("old")})
	etag := h.get("a.md").header.Get("ETag")

	replies := append([]string{`{}`, `{"res":"weird"}`, `{"op":"other"}`, `{"res":"ok","err":"boom"}`}, testserver.ErrorReplies...)
	for _, reply := range replies {
		h.remote.SetHook(faultOn("chunk", "a.md", testserver.Fault{Reply: reply}))
		resp := h.put("a.md", "new", map[string]string{"If-Match": etag})
		if resp.status != http.StatusInternalServerError {
			t.Fatalf("PUT with ack %s: status=%d body=%s", reply, resp.status, resp.body)
		}
		if got := h.get("a.md"); got.body != "old" || got.header.Get("ETag") != etag {
			t.Fatalf("mirror changed after ack %s: %q", reply, got.body)
		}
	}

	h.remote.SetHook(nil)
	if resp := h.put("a.md", "new", map[string]string{"If-Match": etag}); resp.status != http.StatusOK {
		t.Fatalf("PUT after recovery status=%d body=%s", resp.status, resp.body)
	}
}

func faultOn(op string, path string, fault testserver.Fault) testserver.Hook {
	return func(ev testserver.Event) testserver.Fault {
		if ev.Op == op && ev.Path == path {
			return fault
		}
		return testserver.Fault{}
	}
}

func (h *apiHarness) get(path string) apiResponse {
	h.t.Helper()
	return h.request(http.MethodGet, "/api/notes/"+path, nil, testAPIToken)
}

func (h *apiHarness) put(path string, body string, headers map[string]string) apiResponse {
	h.t.Helper()
	all := map[string]string{"Authorization": "Bearer " + testAPIToken}
	for key, value := range headers {
		all[key] = value
	}
	return h.requestWithHeaders(http.MethodPut, "/api/notes/"+path, strings.NewReader(body), all)
}
