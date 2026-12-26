package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wojas/ob1/internal/clientmeta"
	"github.com/wojas/ob1/internal/syncengine"
)

// The tools of the MCP server are a second front of the Manager, next to the handlers
// of the REST API. What is allowed, and what goes wrong, is decided there for both.

const mcpPath = "/mcp"

const mcpInstructions = `These tools read and change the real notes of a person: an Obsidian vault that syncs to all their devices.
- Change only what was asked. Read a note before you change it, and keep its style.
- Reach the notes only with these tools, never through files or a shell.
- For files that are not text, such as PDFs, run the curl command of get_download_url or get_upload_url. Use a shell only for that.
- Paths are as the tools return them, such as "projects/My plan.md". Letter case matters. Do not encode them.
- An error means that nothing was changed, unless it says otherwise. Do what its hint says. Only say that something is saved if a tool has confirmed it.
- If a change is not allowed, do not retry it or look for another way. Tell the user.
- "Sync state" in a result means that the notes can be out of date. Say so if that matters. Changes can be refused until they are up to date.
- "overwrote" in a result means that your change replaced one of another device. Tell the user: that version is in the history of the note in Obsidian.
- "rejected_changes" in a result means that somebody edited files of the server without these tools. That was undone.`

// answer is what a tool returns. text is for the agent. fields has the same in a
// structured form, if that is not mostly the text of notes again.
type answer struct {
	text   string
	fields map[string]any
	image  *mcp.ImageContent // after the text
}

// mcpTool is a tool and what it needs to know apart from its input.
type mcpTool struct {
	name, description string
	hints             mcp.ToolAnnotations
	// unknown says what to do if the outcome of a change is not known, unless the
	// error does.
	unknown string
}

func reads(name string, description string) mcpTool {
	return mcpTool{name: name, description: description, hints: mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}}
}

// changes describes a tool that changes the vault. idempotent says that the same call has
// no more effect the second time, for example because it is refused.
func changes(name string, description string, destructive bool, idempotent bool, unknown string) mcpTool {
	hints := mcp.ToolAnnotations{DestructiveHint: &destructive, IdempotentHint: idempotent}
	return mcpTool{name: name, description: description, hints: hints, unknown: unknown}
}

// newMCPHandler returns the handler for mcpPath. It does not check the token.
func (s *Server) newMCPHandler() http.Handler {
	text := mcpInstructions
	if limit := s.manager.WriteLimit(); limit.ReadOnly() || len(limit.Folders()) != 0 {
		text += "\n- " + limit.Sentence()
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "ob1", Version: clientmeta.Version()}, &mcp.ServerOptions{
		Instructions: text,
		// The list never changes, and nothing else is offered.
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) { c.CacheScope = "private" },
	})
	s.addTools(server)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          maxBodySize,
		PropagateRequestCancellation: true, // as for REST
	})
	return withTransferBase(handler)
}

// localOrigin reports whether a request may come from where it does. Programs send no
// Origin. A browser does, and only a page of this machine may use the tools.
func localOrigin(r *http.Request) bool {
	for _, origin := range r.Header.Values("Origin") {
		parsed, err := url.Parse(origin)
		if err != nil {
			return false
		}
		host := parsed.Hostname()
		if ip := net.ParseIP(host); !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			return false
		}
	}
	return true
}

// addTool registers a tool, unless it could only be refused.
func addTool[In any](s *Server, server *mcp.Server, tool mcpTool, run func(context.Context, In) (answer, error)) {
	writes := !tool.hints.ReadOnlyHint
	if limit := s.manager.WriteLimit(); writes {
		if limit.ReadOnly() {
			return
		}
		if len(limit.Folders()) != 0 {
			tool.description += " Only possible inside " + limit.names() + "."
		}
	}
	definition := &mcp.Tool{Name: tool.name, Description: tool.description, Annotations: &tool.hints, InputSchema: inputSchema[In]()}
	mcp.AddTool(server, definition, func(ctx context.Context, req *mcp.CallToolRequest, in In) (result *mcp.CallToolResult, _ any, _ error) {
		started := time.Now()
		// Taken before the call, so it never claims more than was true.
		notices := s.manager.stateNotice()
		var out answer
		var err error
		defer func() {
			// Outside of a request handler, a panic would end the whole process.
			if problem := recover(); problem != nil {
				s.logger.Error("mcp tool failed", "tool", tool.name, "panic", problem, "stack", string(debug.Stack()))
				err = errors.New("internal error")
			}
			if writes {
				if count := s.manager.engine.RecentForeign(); count != 0 {
					notices = append(notices, fmt.Sprintf("rejected_changes: %d in the last 24 hours. %s", count, rejectedToolHint))
				}
			}
			s.logger.Info("mcp tool completed", "tool", tool.name, "refused", err != nil, "duration", time.Since(started))
			result = s.manager.toolResult(tool, out, err, notices)
		}()
		if err = checkInput(req.Params.Arguments); err == nil {
			out, err = run(ctx, in)
		}
		return nil, nil, nil
	})
}

// inputSchema is the schema that the SDK would make, except that a number that can be left
// out is not a union with null, which some clients do not understand.
func inputSchema[In any]() *jsonschema.Schema {
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(err) // a mistake in the type, which every test would find
	}
	for _, property := range schema.Properties {
		if len(property.Types) == 2 && property.Types[0] == "null" {
			property.Type, property.Types = property.Types[1], nil
		}
	}
	return schema
}

// checkInput refuses what the JSON package has replaced without an error.
func checkInput(arguments json.RawMessage) error {
	if !utf8.Valid(arguments) {
		return errHTTP(http.StatusBadRequest, "the arguments are not valid UTF-8", "Nothing was changed. Send the text in UTF-8.")
	}
	return checkEscapes(arguments)
}

// withoutPlaces takes the folders of the API out of a text. An agent with these tools does
// not need to know where the files are, and must not go there.
func (m *Manager) withoutPlaces(text string) string {
	places := []string{m.engine.FilesDir(), m.config.Dir}
	if dir, err := filepath.Abs(m.config.Dir); err == nil {
		places = slices.Insert(places, 1, dir) // which can contain the relative one
	}
	for _, place := range places {
		text = strings.ReplaceAll(text, place, "(server)")
	}
	return text
}

func (m *Manager) toolResult(tool mcpTool, out answer, err error, notices []string) *mcp.CallToolResult {
	if err != nil {
		lines := append(errorLines(tool, err), notices...)
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: m.withoutPlaces(strings.Join(lines, "\n"))}}}
	}
	// The notices come first, because the end of a long result can be cut off.
	text := strings.Join(append(notices, out.text), "\n")
	result := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	if out.image != nil {
		result.Content = append(result.Content, out.image)
	}
	if out.fields != nil {
		if len(notices) != 0 {
			out.fields["notices"] = notices // some clients show only the fields
		}
		result.StructuredContent = out.fields
	}
	return result
}

// errorLines describes a refused call in the words of the REST API, except where those
// are about HTTP.
func errorLines(tool mcpTool, err error) []string {
	var unknown *syncengine.UnknownOutcomeError
	var partial *syncengine.RenameError
	described := describe(err)
	if errors.As(err, &unknown) && !errors.As(err, &partial) {
		described.toolHint = tool.unknown
		if described.extra["created_folders"] != nil {
			described.toolHint += " " + createdFoldersHint
		}
	}
	message, hint := described.message, described.hint
	if described.toolMessage != "" {
		message = described.toolMessage
	}
	if described.toolHint != "" {
		hint = described.toolHint
	}
	title := "Error: "
	if described.status == http.StatusBadGateway || described.status == http.StatusGatewayTimeout {
		title = "OUTCOME UNKNOWN: "
	}
	lines := []string{title + strings.TrimSpace(message)}
	if hint != "" {
		lines = append(lines, hint)
	}
	for _, name := range slices.Sorted(maps.Keys(described.extra)) {
		if value, err := json.Marshal(described.extra[name]); err == nil {
			lines = append(lines, name+": "+string(value))
		}
	}
	return lines
}

// stateNotice says how old the mirror is, in at most one line. There is none if it is
// up to date.
func (m *Manager) stateNotice() []string {
	state, lastSync := m.State()
	if state == syncengine.StateLive {
		return nil
	}
	notice := "Sync state: " + string(state) + ". "
	if lastSync.IsZero() {
		notice += "There was no complete sync yet, so notes can be missing."
	} else {
		age := max(time.Since(lastSync), 0).Round(time.Second)
		notice += fmt.Sprintf("The last sync was %s ago, at %s, so later changes can be missing.", age, lastSync.UTC().Format(time.RFC3339))
	}
	switch state {
	case syncengine.StateMirrorError:
		notice += " The server cannot update its copy of the notes. Tell the user, and change nothing until that is solved."
	case syncengine.StateAuthRejected:
		notice += " Changes are not possible until the operator runs `ob1 login` and restarts `ob1 api`. Tell the user."
	}
	return []string{notice}
}
