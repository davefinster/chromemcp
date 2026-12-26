package main

// Passthrough to Google's chrome-devtools-mcp: one stdio instance per
// session, attached to that session's Chrome over its DevTools port, started
// on first use and stopped with the session. Its tools are surfaced as a
// pair — list and call — rather than re-registered one by one, so the
// tool list of this server stays stable across its releases and an agent
// reads the live schemas when it needs them.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// defaultDevToolsTimeout is how long one passthrough call may take, and how
// long it may wait for its turn before that.
const defaultDevToolsTimeout = 2 * time.Minute

// errDevToolsClosed is what a call gets when its session's Chrome was closed
// under it.
var errDevToolsClosed = errors.New("the session's Chrome was closed (parked, stopped or deleted) while chrome-devtools-mcp was working on it")

// devtoolsClient is one session's chrome-devtools-mcp process.
//
// Nothing here may wait on that process without a limit. It is somebody
// else's program driving a browser, and it can stop answering; and the
// context a tool call arrives with does not end when the client that made
// the call gives up (a stateless HTTP server is told nothing of that). So
// every call carries its own deadline, and close never waits on a call: it
// kills the process, which is also what ends the call.
type devtoolsClient struct {
	label   string // the session, for the log
	cmdline string
	port    int
	timeout time.Duration
	verbose bool

	// gate admits one call at a time, as chrome-devtools-mcp runs them. A
	// channel, so that a call waiting its turn can give up; close does not
	// take it.
	gate chan struct{}

	mu      sync.Mutex // guards the fields below; never held across a wait
	session *mcp.ClientSession
	cmd     *exec.Cmd
	tools   []*mcp.Tool
	closed  bool

	// viaExit: the session has an exit (exit.go), and what this server
	// does for it should not name its pages to anyone from here.
	viaExit bool
}

// newDevToolsClient is the passthrough of the session called label, to the
// Chrome whose DevTools port is port. The command line is a program and its
// arguments, space-separated (no quoting needed for the forms this takes: a
// path, or "npx -y chrome-devtools-mcp@x.y.z").
func newDevToolsClient(label, cmdline string, port int, timeout time.Duration, verbose bool) *devtoolsClient {
	if timeout <= 0 {
		timeout = defaultDevToolsTimeout
	}
	return &devtoolsClient{label: label, cmdline: cmdline, port: port, timeout: timeout, verbose: verbose,
		gate: make(chan struct{}, 1)}
}

// enter takes the call's turn. It gives up when ctx ends, or when the
// client's timeout has passed and the turn has still not come.
func (dc *devtoolsClient) enter(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, dc.timeout)
	defer cancel()
	select {
	case dc.gate <- struct{}{}:
		return nil
	default:
		stage(ctx, "waiting for chrome-devtools-mcp to end an earlier call on the session")
	}
	select {
	case dc.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		if dc.isClosed() {
			return errDevToolsClosed
		}
		return fmt.Errorf("chrome-devtools-mcp is still busy with an earlier call on this session; try again shortly")
	}
}

func (dc *devtoolsClient) leave() { <-dc.gate }

func (dc *devtoolsClient) isClosed() bool {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	return dc.closed
}

// connect returns the subprocess's session and tools, starting it if it is
// not running. The caller has the gate.
func (dc *devtoolsClient) connect(ctx context.Context) (*mcp.ClientSession, []*mcp.Tool, error) {
	dc.mu.Lock()
	sess, tools, closed := dc.session, dc.tools, dc.closed
	dc.mu.Unlock()
	if closed {
		return nil, nil, errDevToolsClosed
	}
	if sess != nil {
		return sess, tools, nil
	}
	parts := strings.Fields(dc.cmdline)
	if len(parts) == 0 {
		return nil, nil, fmt.Errorf("no chrome-devtools-mcp command configured")
	}
	stage(ctx, "starting chrome-devtools-mcp")
	args := append(parts[1:],
		"--browserUrl", fmt.Sprintf("http://127.0.0.1:%d", dc.port),
		"--no-usage-statistics",
		"--screenshotFormat", "jpeg",
		"--screenshotQuality", "70",
	)
	if dc.viaExit {
		// Performance traces otherwise look their page up with Google.
		args = append(args, "--no-performance-crux")
	}
	cmd := exec.Command(parts[0], args...)
	cmd.Env = append(os.Environ(), "CHROME_DEVTOOLS_MCP_NO_USAGE_STATISTICS=1")
	if dc.verbose {
		cmd.Stderr = os.Stderr
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "chromemcp", Version: version}, nil)
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second) // npx may have to fetch it
	defer cancel()
	sess, err := client.Connect(cctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("starting chrome-devtools-mcp (%s): %w", dc.cmdline, err)
	}
	res, err := sess.ListTools(cctx, nil)
	if err != nil {
		endPassthrough(sess, cmd)
		return nil, nil, fmt.Errorf("listing chrome-devtools-mcp tools: %w", err)
	}
	dc.mu.Lock()
	if dc.closed {
		// Closed while this was starting: nothing is left to stop it later.
		dc.mu.Unlock()
		endPassthrough(sess, cmd)
		return nil, nil, errDevToolsClosed
	}
	dc.session, dc.cmd, dc.tools = sess, cmd, res.Tools
	dc.mu.Unlock()
	return sess, res.Tools, nil
}

func (dc *devtoolsClient) listTools(ctx context.Context) ([]*mcp.Tool, error) {
	if err := dc.enter(ctx); err != nil {
		return nil, err
	}
	defer dc.leave()
	ctx, cancel := context.WithTimeout(ctx, dc.timeout)
	defer cancel()
	_, tools, err := dc.connect(ctx)
	return tools, err
}

// call forwards one tool call. A page-scoped tool called without a pageId
// is routed to the page at currentURL (this server's current tab). A dead
// subprocess is restarted once. One that has not answered when the timeout
// passes is stopped, and the call fails saying so: its state cannot be
// known, and it runs its calls one at a time, so every later call would
// wait behind this one.
func (dc *devtoolsClient) call(parent context.Context, name string, args map[string]any, currentURL string) (*mcp.CallToolResult, error) {
	if args == nil {
		args = map[string]any{} // the server wants an object, not nothing
	}
	if err := dc.enter(parent); err != nil {
		return nil, err
	}
	defer dc.leave()
	// The time a call is allowed starts when it has its turn: one that
	// waited behind another is owed as long as that one had.
	ctx, cancel := context.WithTimeout(parent, dc.timeout)
	defer cancel()
	for attempt := 0; attempt < 2; attempt++ {
		sess, tools, err := dc.connect(ctx)
		if err != nil {
			return nil, err
		}
		// asked is the tool the subprocess owes an answer to, for whoever
		// reads why it was stopped: not always the one that was called.
		asked := name
		if _, given := args["pageId"]; !given && currentURL != "" && wantsPageID(tools, name) {
			stage(ctx, "waiting for chrome-devtools-mcp to answer list_pages, asked to find the tab's page for %s", name)
			if id, ok := pageIDFor(ctx, sess, currentURL); ok {
				args["pageId"] = id
			} else if ctx.Err() != nil {
				asked = "list_pages (asked to find the tab's page for " + name + ")"
			}
		}
		stage(ctx, "waiting for chrome-devtools-mcp to answer %s", asked)
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err == nil {
			return res, nil
		}
		if dc.isClosed() {
			return nil, errDevToolsClosed
		}
		if parent.Err() != nil {
			return nil, err // the caller's own end, not the subprocess's doing
		}
		if ctx.Err() != nil {
			dc.drop(sess)
			logf("session %s: chrome-devtools-mcp did not answer %s within %s; stopped it", dc.label, asked, dc.timeout)
			return nil, fmt.Errorf("chrome-devtools-mcp did not answer %s within %s, so its process was stopped. "+
				"The next devtools call starts a new one, without what the old one had collected (network requests, console messages). "+
				"The session and the browser_* tools are unaffected; if this call stalls again, do without it on this session", asked, dc.timeout)
		}
		// Connection-level failure: drop the subprocess and try a fresh one.
		if strings.Contains(err.Error(), "closed") || strings.Contains(err.Error(), "EOF") || strings.Contains(err.Error(), "broken pipe") {
			dc.drop(sess)
			continue
		}
		return nil, err
	}
	return nil, fmt.Errorf("chrome-devtools-mcp did not answer")
}

// drop stops the subprocess, if it is still the one sess belongs to, so
// that the next call starts another.
func (dc *devtoolsClient) drop(sess *mcp.ClientSession) {
	dc.mu.Lock()
	if dc.session != sess {
		dc.mu.Unlock()
		return
	}
	cmd := dc.cmd
	dc.session, dc.cmd, dc.tools = nil, nil, nil
	dc.mu.Unlock()
	endPassthrough(sess, cmd)
}

// close stops the subprocess for good: a call in flight fails, and none
// starts another. It returns at once whatever the subprocess is doing --
// parking a session begins here, with the session's lock held.
func (dc *devtoolsClient) close() {
	dc.mu.Lock()
	sess, cmd := dc.session, dc.cmd
	dc.session, dc.cmd, dc.tools, dc.closed = nil, nil, nil, true
	dc.mu.Unlock()
	endPassthrough(sess, cmd)
}

// endPassthrough stops a chrome-devtools-mcp process without waiting for
// it. The kill comes first: closing the MCP session waits for the calls in
// flight, and a stalled one ends only when the process does. The close then
// reaps the process, on a goroutine of its own.
func endPassthrough(sess *mcp.ClientSession, cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		cmd.Process.Kill()
	}
	if sess != nil {
		go sess.Close()
	}
}

// wantsPageID reports whether a tool's input schema has a pageId property
// (chrome-devtools-mcp's page-scoped tools, with its page-id routing on).
func wantsPageID(tools []*mcp.Tool, name string) bool {
	for _, t := range tools {
		if t.Name != name || t.InputSchema == nil {
			continue
		}
		b, err := json.Marshal(t.InputSchema)
		if err != nil {
			return false
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if json.Unmarshal(b, &schema) != nil {
			return false
		}
		_, ok := schema.Properties["pageId"]
		return ok
	}
	return false
}

var pageLineRe = regexp.MustCompile(`(?m)^(\d+): .*\((\S+)\)`)

// pageIDFor asks chrome-devtools-mcp for its page list and returns the id
// of the page at url, so a call can be routed to this server's current tab.
func pageIDFor(ctx context.Context, sess *mcp.ClientSession, url string) (int, bool) {
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "list_pages", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		return 0, false
	}
	for _, c := range res.Content {
		tc, ok := c.(*mcp.TextContent)
		if !ok {
			continue
		}
		for _, m := range pageLineRe.FindAllStringSubmatch(tc.Text, -1) {
			if m[2] == url {
				n, err := strconv.Atoi(m[1])
				return n, err == nil
			}
		}
	}
	return 0, false
}

// describeTools renders the passthrough's tool list compactly.
func describeTools(tools []*mcp.Tool) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d tools from chrome-devtools-mcp; call them with devtools_call(session_id, tool, arguments).\n\n", len(tools))
	for _, t := range tools {
		fmt.Fprintf(&sb, "## %s\n%s\n", t.Name, strings.TrimSpace(t.Description))
		if t.InputSchema != nil {
			if b, err := json.Marshal(t.InputSchema); err == nil && string(b) != "{}" {
				fmt.Fprintf(&sb, "input schema: %s\n", b)
			}
		}
		sb.WriteString("\n")
	}
	return sb.String()
}
