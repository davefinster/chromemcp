package main

// The live view as an MCP App (SEP-1865): the browser a live-view link
// shows, drawn inside the conversation by a host that renders apps --
// claude.ai, Claude Desktop, the mobile apps -- so the person the agent works
// for can watch a session, take it over and hand it back without leaving the
// chat.
//
// An app is two declarations and a page. A tool names a ui:// resource in
// its _meta; the resource is one self-contained HTML document; the host
// loads that document in a sandboxed frame of an origin of its own beside
// the tool's call and talks to it in JSON-RPC over postMessage. The page
// (appview.html) speaks that protocol itself -- it is a handful of messages
// -- and shows the session over the websockets the link's own pages use
// (view.go, castview.go), which is why the resource declares this server's
// origin to the host's content security policy and nothing else.
//
// What a view needs to connect is a ticket: a view token and what it opens.
// One rides in the _meta of the result of each tool that opens a view --
// _meta, not structuredContent, because a client that shows a model the
// structured result in place of the text would take the words away from it
// -- and view_ticket, a tool only the app may call, issues another whenever
// a view starts again: a conversation reopened next week still holds last
// week's result, token and all. view_ticket never starts a Chrome unless it
// is asked to, so reading an old conversation does not resume a parked
// session, or park the one in use to make room for it.

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed appview.html
var appViewSource string

const (
	// appMIME marks a resource as an MCP App's document.
	appMIME = "text/html;profile=mcp-app"
	// appExtension is the MCP extension the app belongs to.
	appExtension = "io.modelcontextprotocol/ui"
	// appMetaKey is where a tool result carries its view's ticket.
	appMetaKey = "chromemcp/view"
	// appAssets is where noVNC's modules are served for the app to import.
	appAssets = "/app/novnc/"
)

// appTools are the tools whose calls can open a view: each returns one
// session, running.
var appTools = []string{"session_view", "session_start", "session_resume"}

// appView is the app as this server serves it.
type appView struct {
	uri   string          // ui://chromemcp/view-<hash>.html: a new address whenever the page changes, since hosts cache by it
	html  string          // the document
	tools map[string]bool // the tools that open a view
	meta  mcp.Meta        // the resource's _meta: what the host's sandbox must allow
}

// newAppView prepares the app for the tools named, or returns nil when
// there are none or nowhere for a view to connect to (stdio).
func newAppView(tools []string, viewBase string) (*appView, error) {
	on := map[string]bool{}
	for _, t := range tools {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		ok := false
		for _, k := range appTools {
			ok = ok || k == t
		}
		if !ok {
			return nil, fmt.Errorf("-app-tools: %q cannot open a view (those that can: %s)", t, strings.Join(appTools, ", "))
		}
		on[t] = true
	}
	if len(on) == 0 || viewBase == "" {
		return nil, nil
	}
	u, err := url.Parse(viewBase)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("the view URL %q is not one an app could connect to", viewBase)
	}
	origin := u.Scheme + "://" + u.Host
	ws := "ws://" + u.Host
	if u.Scheme == "https" {
		ws = "wss://" + u.Host
	}
	html := strings.Replace(appViewSource, "/*PASTE_JS*/", pasteJS, 1)
	sum := sha256.Sum256([]byte(html))
	return &appView{
		uri:   "ui://chromemcp/view-" + hex.EncodeToString(sum[:6]) + ".html",
		html:  html,
		tools: on,
		meta: mcp.Meta{"ui": map[string]any{
			// The websockets and the paste; and noVNC's modules, which the
			// page imports from here for a session that has a display.
			"csp": map[string]any{
				"connectDomains":  []string{origin, ws},
				"resourceDomains": []string{origin},
			},
			// Copying out of the session, onto the viewer's clipboard.
			"permissions":   map[string]any{"clipboardWrite": map[string]any{}},
			"prefersBorder": false, // the page draws its own frame
		}},
	}, nil
}

// toolMeta is the _meta of a tool that opens a view, or nil.
func (v *appView) toolMeta(tool string) mcp.Meta {
	if v == nil || !v.tools[tool] {
		return nil
	}
	// The second key is the older flat spelling, which the SDK's own
	// helpers still write beside the first.
	return mcp.Meta{"ui": map[string]any{"resourceUri": v.uri}, "ui/resourceUri": v.uri}
}

// viewTicket is what a view connects with.
type viewTicket struct {
	Session string `json:"session"`
	State   string `json:"state"` // running or parked
	// Base is …/view/<token>: the websockets and the paste are beneath it.
	Base string `json:"base"`
	// Expires is when the token stops opening connections, in ms since the
	// epoch. It also orders the views of one session, of which the newest
	// is the live one: a view given only a result's words can read it there.
	Expires int64 `json:"expires"`
	Issued  int64 `json:"issued"`
	// Kinds are the ways to show the session, best first: rfb is its whole
	// display (Chrome's own window, dialogs and all), cast the page alone.
	Kinds  []string `json:"kinds"`
	Assets string   `json:"assets,omitempty"` // where noVNC's modules are, for rfb
	Link   string   `json:"link"`             // the page a person can open in a tab of its own
	Mode   string   `json:"mode"`
	Device string   `json:"device,omitempty"`
	Label  string   `json:"label,omitempty"`
	Width  int      `json:"width"`
	Height int      `json:"height"`
}

// ticket issues a view token for a session and describes what it opens.
// It takes no lock of the session's: a view asks while an agent's action
// holds it (view.go).
func (a *mcpApp) ticket(s *session) *viewTicket {
	tok, exp := a.mgr.views.issue(s.meta.ID)
	base := a.mgr.cfg.ViewBase + "/view/" + tok
	t := &viewTicket{
		Session: s.meta.ID, State: s.state(), Base: base,
		Expires: exp.UnixMilli(), Issued: time.Now().UnixMilli(),
		Kinds: []string{"cast"}, Link: base + "/cast",
		Mode: s.meta.Mode, Device: s.meta.deviceName(), Label: s.meta.Label,
		Width: s.meta.Width, Height: s.meta.Height,
	}
	// A headful session here is on an Xvnc display; a parked one will be
	// again when it resumes.
	onDisplay := s.vnc.Load() != nil
	if t.State != "running" {
		onDisplay = s.meta.Mode == modeHeadful && s.meta.Node == "" && a.mgr.cfg.Xvnc != ""
	}
	if onDisplay && a.views != nil && a.views.available() {
		t.Kinds = []string{"rfb", "cast"}
		t.Assets = a.mgr.cfg.ViewBase + strings.TrimSuffix(appAssets, "/")
		t.Link = base + "/vnc.html?autoconnect=1&resize=scale&path=ws"
	}
	return t
}

// withView adds a ticket for the session to the result of a tool that opens
// a view. The result's words are left as they are.
func (a *mcpApp) withView(tool string, res *mcp.CallToolResult, s *session) *mcp.CallToolResult {
	if a.app == nil || !a.app.tools[tool] || res == nil || s == nil || a.mgr.cfg.ViewBase == "" {
		return res
	}
	if res.Meta == nil {
		res.Meta = mcp.Meta{}
	}
	res.Meta[appMetaKey] = a.ticket(s)
	return res
}

type viewTicketIn struct {
	SessionID string `json:"session_id" jsonschema:"the session the view shows"`
	Resume    bool   `json:"resume,omitempty" jsonschema:"start the session's Chrome again if it is parked; otherwise a parked session stays parked"`
}

// viewTicketTool serves the app: a fresh ticket for a view that has
// started again, or whose token has run out.
func (a *mcpApp) viewTicketTool(ctx context.Context, req *mcp.CallToolRequest, in viewTicketIn) (*mcp.CallToolResult, any, error) {
	if a.mgr.cfg.ViewBase == "" {
		return nil, nil, fmt.Errorf("live views need the HTTP transport (serve -http)")
	}
	var s *session
	var err error
	if in.Resume {
		s, err = a.mgr.running(ctx, in.SessionID)
	} else {
		s, err = a.mgr.get(in.SessionID)
	}
	if err != nil {
		return nil, nil, err
	}
	if in.Resume {
		s.touch()
	}
	t := a.ticket(s)
	res := text(fmt.Sprintf("session %s is %s", t.Session, t.State))
	// Structured as well as in _meta: nothing but the app reads this
	// tool's result, and a host may hand a view either.
	res.StructuredContent = t
	res.Meta = mcp.Meta{appMetaKey: t}
	return res, nil, nil
}

// registerApp adds the app's resource and its own tool to the server.
func (a *mcpApp) registerApp(s *mcp.Server) {
	v := a.app
	if v == nil {
		return
	}
	read := func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		// Whatever address was asked for gets the page as it is now: a
		// conversation from before the last change names the old one.
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI: req.Params.URI, MIMEType: appMIME, Text: v.html, Meta: v.meta,
		}}}, nil
	}
	const desc = "The live view of a browser session, for a host that renders MCP Apps."
	s.AddResource(&mcp.Resource{URI: v.uri, Name: "live-view", Title: "Live browser view", Description: desc, MIMEType: appMIME, Meta: v.meta}, read)
	s.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: "ui://chromemcp/{page}", Name: "live-view-earlier", Title: "Live browser view",
		Description: desc + " Earlier addresses of it.", MIMEType: appMIME}, read)
	mcp.AddTool(s, &mcp.Tool{
		Name: "view_ticket",
		Description: "For the live-view app, not for agents (who want session_view): what a view of a session connects with, " +
			"without starting the session's Chrome unless resume is set.",
		Annotations: acts("Live-view ticket"),
		Meta:        mcp.Meta{"ui": map[string]any{"visibility": []string{"app"}}},
	}, a.viewTicketTool)
}

// serveAppAssets is /app/novnc/: noVNC's client modules, for the app to
// import into a page of another origin. They are the distribution's own
// files and say nothing about this server, so they need no token; they do
// need to be readable across origins, as a module script is fetched.
func (h *viewHandler) serveAppAssets(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	p := path.Clean("/" + strings.TrimPrefix(r.URL.Path, appAssets))
	// The client's own modules and what they import, nothing else of the
	// directory.
	if !h.ok || !strings.HasSuffix(p, ".js") || !(strings.HasPrefix(p, "/core/") || strings.HasPrefix(p, "/vendor/")) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=3600")
	r2 := r.Clone(r.Context())
	r2.URL.Path = p
	h.files.ServeHTTP(w, r2)
}
