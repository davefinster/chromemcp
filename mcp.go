package main

// The MCP surface, on the official Go SDK, over its Streamable HTTP
// transport behind the OAuth stack in oauth.go. Three groups of tools: sessions
// (start / list / resume / stop / delete / live view), identities (the
// persistent logged-in profiles), and the browser itself, plus the pair
// that passes a session through to chrome-devtools-mcp.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpInstructions = `This server gives you Chrome browsers of your own. Each SESSION is one Chrome
instance on its own fresh profile — like the first launch on a clean workstation —
either headless or headful (headful renders on a private display a person can watch
and take over through a live-view link; it also looks like an ordinary browser to sites
that dislike headless ones). Sessions are ephemeral: an idle one is parked (Chrome
closed, profile kept, resumable) and an old one is deleted; session_list shows what
still exists.

IDENTITIES are the persistent part: named snapshots of a profile that the owner has
logged into (Google, etc.). session_start with identity="<name>" begins already
signed in. To create or refresh one: start a HEADFUL session, ask for session_view
and give the owner the link so they can sign in themselves (passkeys, 2FA), then
identity_save. Never try to enter someone's credentials yourself.

The owner's ways of signing in come with them to the live view. A security key or
passkey a site asks for is offered to the owner there and answered by their own browser
and key, when their browser is set up for it. A password manager's extension
(session_start extensions=["1password"]) is part of an identity once the owner has
signed in to it at the live view: it fills logins and answers passkeys in the session,
and its own pages and prompts are the owner's — the browser tools neither open nor
read them. Identities that share a sign-in (identity_share) keep one site's login alive
across all their sessions, on every device.

Working a page: browser_navigate, then browser_snapshot for the interactive elements
with refs (e12) — click and type by ref, or by text/selector, or by coordinates from a
screenshot. Most actions return a screenshot so you can see the result; pass
screenshot=false when you only need the text. browser_read gives the page's text
cheaply; browser_screenshot with labels=true overlays the refs on the picture.

FILES: to give a site a file — an attachment, a photo, a spreadsheet — get it onto the
session first, then browser_upload hands it to the page's file input, which is what a
person choosing it in the file dialog does. Target the input, or the upload button whose
file chooser is then caught. A session's files live and die with it; file_list shows what
one holds.

There are three roads onto a session, and file_put is the dearest of them: base64 in a
tool call costs about 1.4 characters of context per byte, so keep it for small things.
Anything the session can DOWNLOAD is free — Chrome saves it into the session and it
appears in file_list ready to upload, so "fetch it from one site and give it to another"
never touches your context at all. And when the file is on a person's machine,
file_upload_url gives you a link to send them: they drop the file on the page, it lands
on the session, and you carry on.

devtools_tools / devtools_call pass a session through to Google's chrome-devtools-mcp
(network requests, performance traces, emulation, and more) on the same Chrome.

DEVICE PROFILES: by default a session looks like a Windows 11 PC running Chrome to the
sites it visits — user agent, client hints, navigator.platform, screen, GPU — which is
what most sites expect of an ordinary visitor. session_start device="linux" is this
server's own Chrome as it is, for comparing how a site treats the two. Where this
server has a Mac node, device="mac" is a real Mac's Chrome (its own GPU and fonts,
nothing emulated but the headless tells), headless or headful, with identities as
anywhere else. timezone and locale are set per session the same way. Where this server
has exits, exit="<name>" sends the session's traffic out through a machine in another
place, for pages that depend on the visitor's country.`

type mcpApp struct {
	mgr   *manager
	views *viewHandler
	calls *callLog
	// guidance is what whoever runs this server wants agents to know about
	// it -- the setups to prefer, the identities to use for what (-guidance).
	guidance string
	// app is the live view as an MCP App (appview.go); nil when no tool
	// opens one.
	app *appView
}

// instructions are the server's instructions with the deployment's guidance
// first. First, because a client may cut instructions short (claude.ai does,
// at a couple of thousand characters) and the generic text is the part an
// agent can best do without.
func (a *mcpApp) instructions() string {
	if a.guidance == "" {
		return mcpInstructions
	}
	return "THIS DEPLOYMENT: guidance from whoever runs this server. Follow it unless the user asks for something else.\n" +
		a.guidance + "\n\n" + mcpInstructions
}

// runMCP serves until ctx is done, then drains briefly and returns.
func runMCP(ctx context.Context, app *mcpApp, httpAddr string, oauthCfg *oauthConfig, views *viewHandler, verbose bool) error {
	var logger *slog.Logger
	if verbose {
		logger = slog.New(slog.NewTextHandler(logWriter{}, nil))
	}
	app.views = views
	server := newMCPServer(app, logger)
	if httpAddr == "" {
		return server.Run(ctx, &mcp.StdioTransport{})
	}
	handler, err := newHTTPHandler(server, oauthCfg, logger)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	// Unauthenticated on purpose: the edge's backend check and the kubelet
	// probe carry no token. It reveals only liveness and counts.
	mux.Handle("/healthz", app)
	// The live view and the upload link authenticate with their own
	// short-lived tokens (view.go, upload.go): a browser following a link,
	// or a curl sending a file, cannot present the bearer token.
	mux.Handle("/view/", views)
	// noVNC's modules, for the live view as an app (appview.go).
	mux.HandleFunc(appAssets, views.serveAppAssets)
	mux.Handle("/upload/", &uploadHandler{mgr: app.mgr})
	mux.Handle("/", handler)
	if oauthCfg != nil {
		logf("Streamable HTTP on http://%s as OAuth resource %s (issuer %s)", httpAddr, oauthCfg.PublicURL, oauthCfg.Issuer)
	} else {
		logf("Streamable HTTP on http://%s (no auth of its own — keep it on localhost)", httpAddr)
	}
	srv := &http.Server{Addr: httpAddr, Handler: mux, ReadHeaderTimeout: 30 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		logf("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// ServeHTTP is /healthz.
func (a *mcpApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	running, parked := 0, 0
	for _, s := range a.mgr.list() {
		if s.isRunningQuick() {
			running++
		} else {
			parked++
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok": true, "version": version,
		"sessions": map[string]int{"running": running, "parked": parked},
		"headful":  a.mgr.cfg.Xvnc != "",
		"devtools": a.mgr.cfg.DevToolsMCP != "",
	})
}

// dumpState is the server's part of a dump (dump.go): the calls in flight,
// then the sessions.
func (a *mcpApp) dumpState(w io.Writer) {
	calls := a.calls.inFlight()
	fmt.Fprintf(w, "calls in flight: %d\n", len(calls))
	for _, line := range calls {
		fmt.Fprintf(w, "  %s\n", line)
	}
	sessions := a.mgr.list()
	fmt.Fprintf(w, "sessions: %d\n", len(sessions))
	for _, s := range sessions {
		state := s.state()
		if s.mu.TryLock() {
			s.mu.Unlock()
		} else {
			state += ", busy"
		}
		fmt.Fprintf(w, "  %s: %s, %s%s, last used %s ago, %d watching\n", s.meta.ID, state, s.meta.Mode, s.meta.deviceSuffix(),
			time.Since(time.Unix(0, s.lastUsed.Load())).Round(time.Second), s.viewers.Load())
	}
}

func newMCPServer(app *mcpApp, logger *slog.Logger) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "chromemcp",
		Title:   "Chrome browser sessions",
		Version: version,
	}, &mcp.ServerOptions{Instructions: app.instructions(), Logger: logger})
	if app.calls == nil {
		app.calls = newCallLog()
	}
	server.AddReceivingMiddleware(app.calls.middleware)
	app.register(server)
	app.registerApp(server)
	return server
}

func newHTTPHandler(server *mcp.Server, oauthCfg *oauthConfig, logger *slog.Logger) (http.Handler, error) {
	sopts := &mcp.StreamableHTTPOptions{Stateless: true, Logger: logger}
	if oauthCfg != nil {
		sopts.DisableLocalhostProtection = true
	}
	handler := rememberRequest(mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server }, sopts))
	if oauthCfg != nil {
		return newOAuthHandler(context.Background(), oauthCfg, handler)
	}
	return handler, nil
}

func readOnly(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true}
}

func acts(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, DestructiveHint: ptr(false)}
}

func destructive(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, DestructiveHint: ptr(true)}
}

func ptr[T any](v T) *T { return &v }

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func (r *result) toolResult() *mcp.CallToolResult {
	out := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Join(r.lines, "\n")}}}
	if len(r.image) > 0 {
		out.Content = append(out.Content, &mcp.ImageContent{Data: r.image, MIMEType: r.mime})
	}
	return out
}

// ---- tool inputs ----

type sessionStartIn struct {
	Mode     string `json:"mode,omitempty" jsonschema:"headless (default) or headful. Headful runs on a display the owner can watch and drive via session_view, and is the mode for logging into accounts and for sites that block headless browsers"`
	Identity string `json:"identity,omitempty" jsonschema:"start on a copy of this saved identity's profile, i.e. already logged in as that user (identity_list)"`
	Label    string `json:"label,omitempty" jsonschema:"a short note on what the session is for, shown by session_list"`
	Viewport string `json:"viewport,omitempty" jsonschema:"page size WxH, e.g. 1280x800 (the server default) or 390x844 for a phone-sized page"`
	Device   string `json:"device,omitempty" jsonschema:"device profile the browser presents to sites: windows (the default: a Windows 11 PC running Chrome, with Windows user agent and client hints, navigator.platform Win32, 1920x1080 screen, NVIDIA GPU strings) or linux (this server's own Chrome as it is, no emulation), or mac where offered (a real Mac's Chrome on a node: its own GPU and fonts)"`
	Timezone string `json:"timezone,omitempty" jsonschema:"IANA time zone the browser runs in, e.g. Europe/London or Australia/Sydney (default: the zone of the machine Chrome runs on -- this server's own, which is UTC in a stock container unless the deployment sets TZ; for device=mac, the Mac's)"`
	Locale   string `json:"locale,omitempty" jsonschema:"browser language as a tag, e.g. en-US, en-GB, de-DE: sets Accept-Language, navigator.language and the Intl defaults (default: the language of the machine Chrome runs on -- this server's, en-US in a stock container; for device=mac, the Mac account's)"`
	Exit     string `json:"exit,omitempty" jsonschema:"where the browser's traffic reaches the internet from, for a page that depends on the visitor's country: a machine elsewhere that makes the connections, so sites see its address. timezone and locale default to that place's. Pages load more slowly, and not at all while that machine is down. Not with device=mac. Leave out for this server's own connection"`
	URL      string `json:"url,omitempty" jsonschema:"open this URL right away"`
	// DisablePasskeys is passkeys.go's switch.
	DisablePasskeys bool `json:"disable_passkeys,omitempty" jsonschema:"hide passkeys and security keys (WebAuthn) from sites for this session, so a sign-in offers its other methods -- a phone prompt, a code -- and never asks for a key at all. Only when the owner asks for it: without it, a security-key request in a session they are watching is passed to their own browser and key, and a password manager extension in the session answers passkeys itself"`
	// Extensions is extensions.go's.
	Extensions []string `json:"extensions,omitempty" jsonschema:"browser extensions to put in the session, for the owner to sign in to at the live view and keep with identity_save: 1password. Only for a session that will become, or refresh, an identity; a session started from an identity that has the extension needs nothing here. On device=mac Chrome installs it by itself within a minute; elsewhere this needs mode=headful and opens the extension's Chrome Web Store page, where the owner clicks Add to Chrome"`
}

type sessionIn struct {
	SessionID string `json:"session_id" jsonschema:"the session, from session_start or session_list"`
}

type identityShareIn struct {
	Name       string   `json:"name,omitempty" jsonschema:"the shared sign-in's name (default: google)"`
	Identities []string `json:"identities,omitempty" jsonschema:"the identities that share it, as the complete list. One is allowed: its sessions then keep each other's sign-in fresh. Leave out, with domains too, to see what is shared"`
	Domains    []string `json:"domains,omitempty" jsonschema:"the sites whose sign-in is shared, as domains that cover their subdomains (default: google.com, youtube.com)"`
	Remove     bool     `json:"remove,omitempty" jsonschema:"stop sharing: forget this shared sign-in and the cookies it holds. The identities keep their own snapshots"`
}

type identitySaveIn struct {
	SessionID string `json:"session_id" jsonschema:"the session whose profile to snapshot; its Chrome is closed cleanly, copied, and started again"`
	Name      string `json:"name" jsonschema:"identity name: lowercase letters, digits, '.', '_', '-'"`
	Note      string `json:"note,omitempty" jsonschema:"what is logged in, e.g. 'google me@example.com'"`
	Overwrite bool   `json:"overwrite,omitempty" jsonschema:"replace an existing identity of that name"`
}

type identityIn struct {
	Name string `json:"name" jsonschema:"the identity's name"`
}

type filePutIn struct {
	SessionID string `json:"session_id" jsonschema:"the session to put the file on; it lives and dies with that session"`
	Name      string `json:"name" jsonschema:"the file name the site will see, with the extension it expects: photo.jpg, resume.pdf, rows.csv"`
	Content   string `json:"content,omitempty" jsonschema:"the file's bytes, base64-encoded (a data: URL is accepted too). Use this for anything binary"`
	Text      string `json:"text,omitempty" jsonschema:"the file's contents as plain text, instead of content, for a text file (csv, json, svg, txt…)"`
	Overwrite bool   `json:"overwrite,omitempty" jsonschema:"replace a file of that name the session already holds"`
	Append    bool   `json:"append,omitempty" jsonschema:"add these bytes to the end of a file of that name instead of replacing it, creating it if there is none — the way to send something too big for one call, chunk by chunk. The file is only complete once the last chunk has landed"`
}

type uploadURLIn struct {
	SessionID string `json:"session_id" jsonschema:"the session the files should land on"`
	Name      string `json:"name,omitempty" jsonschema:"pin the link to this one file name; by default it takes any file, under the name the sender gives it"`
}

type fileNameIn struct {
	SessionID string `json:"session_id" jsonschema:"the session"`
	Name      string `json:"name" jsonschema:"the file's name, as file_list shows it"`
}

type uploadIn struct {
	tabIn
	targetSpec
	Files []string `json:"files" jsonschema:"names of files this session holds — file_list shows them, whether they were put there or downloaded — in the order the input should hold them"`
}

// tabIn is the common prefix of the browser tools.
type tabIn struct {
	SessionID  string `json:"session_id" jsonschema:"the session"`
	Tab        string `json:"tab,omitempty" jsonschema:"a tab alias from browser_tabs (t1, t2, …); default the current tab"`
	Screenshot *bool  `json:"screenshot,omitempty" jsonschema:"attach a screenshot of the page after the action (default true)"`
}

func (t tabIn) wantShot() bool { return t.Screenshot == nil || *t.Screenshot }

type navigateIn struct {
	tabIn
	URL       string `json:"url" jsonschema:"the URL; https:// is assumed when no scheme is given"`
	TimeoutMs int    `json:"timeout_ms,omitempty" jsonschema:"how long to wait for the load (default 30000); the page is returned as-is on timeout"`
}

type historyIn struct {
	tabIn
	Action string `json:"action" jsonschema:"back, forward or reload"`
}

type snapshotIn struct {
	tabIn
	Max          int  `json:"max,omitempty" jsonschema:"most elements to list (default 250)"`
	ViewportOnly bool `json:"viewport_only,omitempty" jsonschema:"only elements currently on screen"`
	Labels       bool `json:"labels,omitempty" jsonschema:"draw the refs onto the screenshot (implies screenshot)"`
}

type screenshotIn struct {
	tabIn
	targetSpec
	FullPage bool    `json:"full_page,omitempty" jsonschema:"the whole page, not just the viewport"`
	Labels   bool    `json:"labels,omitempty" jsonschema:"overlay the refs of the last browser_snapshot (take one first)"`
	Format   string  `json:"format,omitempty" jsonschema:"jpeg (default) or png"`
	Quality  int     `json:"quality,omitempty" jsonschema:"jpeg quality 1-100 (default 70)"`
	Scale    float64 `json:"scale,omitempty" jsonschema:"downscale factor, 0 < scale <= 1"`
}

type clickIn struct {
	tabIn
	targetSpec
	X         *float64 `json:"x,omitempty" jsonschema:"viewport x in CSS px, with y, instead of a ref/selector/text (e.g. from a screenshot)"`
	Y         *float64 `json:"y,omitempty"`
	Button    string   `json:"button,omitempty" jsonschema:"left (default), right or middle"`
	Double    bool     `json:"double,omitempty" jsonschema:"double-click"`
	Modifiers string   `json:"modifiers,omitempty" jsonschema:"held modifiers, e.g. Shift or Control+Shift"`
}

type typeIn struct {
	tabIn
	targetSpec
	Text   string `json:"text" jsonschema:"the text to type"`
	Clear  bool   `json:"clear,omitempty" jsonschema:"clear the field first"`
	Submit bool   `json:"submit,omitempty" jsonschema:"press Enter afterwards"`
}

type pressIn struct {
	tabIn
	Key    string `json:"key" jsonschema:"a key with optional modifiers: Enter, Tab, Escape, ArrowDown, Backspace, F5, 'a', Control+a, Shift+Tab, Meta+Enter"`
	Repeat int    `json:"repeat,omitempty" jsonschema:"press it this many times (default 1)"`
}

type hoverIn struct {
	tabIn
	targetSpec
	X *float64 `json:"x,omitempty" jsonschema:"viewport coordinates instead of an element"`
	Y *float64 `json:"y,omitempty"`
}

type scrollIn struct {
	tabIn
	targetSpec
	Direction string `json:"direction,omitempty" jsonschema:"down (default), up, left or right"`
	Amount    int    `json:"amount,omitempty" jsonschema:"pixels (default: most of the viewport)"`
}

type selectIn struct {
	tabIn
	targetSpec
	Value string `json:"value" jsonschema:"the option to choose, by value or by visible text"`
}

type waitIn struct {
	tabIn
	Ms          int    `json:"ms,omitempty" jsonschema:"just wait this long"`
	Selector    string `json:"selector,omitempty" jsonschema:"wait until an element matching this is visible"`
	Text        string `json:"text,omitempty" jsonschema:"wait until this text appears on the page"`
	URLContains string `json:"url_contains,omitempty" jsonschema:"wait until the URL contains this"`
	Gone        bool   `json:"gone,omitempty" jsonschema:"invert: wait until the selector/text is gone"`
	TimeoutMs   int    `json:"timeout_ms,omitempty" jsonschema:"give up after this long (default 10000)"`
}

type readIn struct {
	tabIn
	Selector string `json:"selector,omitempty" jsonschema:"read only this element's text (default: the whole page)"`
	MaxChars int    `json:"max_chars,omitempty" jsonschema:"truncate after this many characters (default 20000)"`
}

type evaluateIn struct {
	tabIn
	Expression string `json:"expression" jsonschema:"JavaScript evaluated in the page; a promise is awaited; the value is returned as JSON"`
	TimeoutMs  int    `json:"timeout_ms,omitempty" jsonschema:"default 15000"`
}

type consoleIn struct {
	SessionID string `json:"session_id"`
	Tab       string `json:"tab,omitempty"`
	Clear     bool   `json:"clear,omitempty" jsonschema:"forget the entries after returning them"`
	Levels    string `json:"levels,omitempty" jsonschema:"comma-separated levels to keep, e.g. error,warning (default all)"`
}

type tabNewIn struct {
	SessionID string `json:"session_id"`
	URL       string `json:"url,omitempty" jsonschema:"open this URL in the new tab (default about:blank)"`
}

type tabRefIn struct {
	SessionID string `json:"session_id"`
	Tab       string `json:"tab" jsonschema:"the tab alias, e.g. t2"`
}

type devtoolsCallIn struct {
	SessionID string         `json:"session_id"`
	Tool      string         `json:"tool" jsonschema:"the chrome-devtools-mcp tool name, from devtools_tools"`
	Arguments map[string]any `json:"arguments,omitempty" jsonschema:"its arguments, per the tool's input schema"`
}

// sessionStartSchema is the reflected schema for sessionStartIn with the
// closed-set arguments -- mode and device -- advertised as enums with their
// defaults, so a client sees the valid values and what it gets without
// asking in the schema itself and not only in the prose. The device list
// comes from the registered profiles, so a new profile is advertised the
// moment it exists. The SDK also validates calls against this and fills the
// defaults in, so the handler sees the same resolution a reader of the
// schema expects.
func sessionStartSchema(names, exits []string) *jsonschema.Schema {
	s, err := jsonschema.For[sessionStartIn](nil)
	if err != nil {
		panic(err)
	}
	s.Properties["mode"].Enum = []any{modeHeadless, modeHeadful}
	s.Properties["mode"].Default = json.RawMessage(strconv.Quote(modeHeadless))
	devs := make([]any, len(names))
	for i, n := range names {
		devs[i] = n
	}
	s.Properties["device"].Enum = devs
	s.Properties["device"].Default = json.RawMessage(strconv.Quote(defaultDevice))
	if len(exits) == 0 {
		delete(s.Properties, "exit")
		s.PropertyOrder = slices.DeleteFunc(s.PropertyOrder, func(p string) bool { return p == "exit" })
	} else {
		for _, n := range exits {
			s.Properties["exit"].Enum = append(s.Properties["exit"].Enum, n)
		}
	}
	exts := []any{}
	for _, n := range knownExtensionNames() {
		exts = append(exts, n)
	}
	plainLists(s)
	s.Properties["extensions"].Items.Enum = exts
	return s
}

// plainLists makes a schema's list arguments plain arrays: the schema
// inferred for a Go slice also admits null, as a two-type union that a
// client reading "type" as one word cannot take.
func plainLists(s *jsonschema.Schema) *jsonschema.Schema {
	for _, p := range s.Properties {
		if slices.Contains(p.Types, "array") {
			p.Type, p.Types = "array", nil
		}
	}
	return s
}

func identityShareSchema() *jsonschema.Schema {
	s, err := jsonschema.For[identityShareIn](nil)
	if err != nil {
		panic(err)
	}
	return plainLists(s)
}

func (a *mcpApp) register(s *mcp.Server) {
	// Where session_view opens the view as an app, an agent should know the
	// person may already be looking at the browser -- and still pass on the
	// link, since it cannot see whether its client drew anything.
	viewInChat := ""
	if a.app.toolMeta("session_view") != nil {
		viewInChat = " A client that renders MCP Apps (claude.ai) also shows this browser live in the conversation, " +
			"where the owner can take control and hand it back; give the link all the same, which opens the same view in a tab of its own."
	}
	// ---- sessions ----
	// The deployment's guidance goes into session_start's description as well
	// as the instructions: it is about how to start a session, and a tool's
	// description is in front of an agent at the moment it chooses.
	startGuidance := ""
	if a.guidance != "" {
		startGuidance = " THIS DEPLOYMENT (follow unless the user asks otherwise): " + a.guidance
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "session_start",
		InputSchema: sessionStartSchema(a.mgr.deviceNames(), a.mgr.exitNames()),
		Description: "Start a new Chrome: a fresh profile (nothing logged in, no history), or a copy of a saved identity's profile " +
			"(already logged in as that user). Returns the session_id every other tool needs. Headless by default; " +
			"mode=headful for a browser a person can watch and drive (session_view), or for sites that block headless Chrome. " +
			"Presents itself to sites as a Windows 11 PC running Chrome unless device=linux asks for this server's own Chrome as it is, " +
			"or device=mac (where offered) runs it on a real Mac; " +
			"timezone and locale set where and in what language it runs." + startGuidance,
		Annotations: acts("Start a browser session"),
		Meta:        a.app.toolMeta("session_start"),
	}, a.sessionStart)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "session_list",
		Description: "The sessions that still exist: running ones and parked ones (Chrome closed, profile kept) that can be resumed. Also the saved identities.",
		Annotations: readOnly("List sessions"),
	}, a.sessionList)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "session_resume",
		Description: "Start Chrome again for a parked session, with its cookies, logins and tabs. Any browser tool does this implicitly; this one just does it explicitly.",
		Annotations: acts("Resume a session"),
		Meta:        a.app.toolMeta("session_resume"),
	}, a.sessionResume)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "session_stop",
		Description: "Park a session: close its Chrome, keep its profile so it can be resumed later. Frees memory; happens by itself after idling.",
		Annotations: acts("Park a session"),
	}, a.sessionStop)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "session_delete",
		Description: "Close a session's Chrome and delete its profile. Nothing of it remains; saved identities are unaffected.",
		Annotations: destructive("Delete a session"),
	}, a.sessionDelete)
	mcp.AddTool(s, &mcp.Tool{
		Name: "session_view",
		Description: "A live-view link: a web page showing that Chrome, with mouse and keyboard, for a person to open. " +
			"Give it to the owner when they need to log in to an account (then identity_save), solve a captcha, or watch. " +
			"Any session has one; a headful one is what to start for a login, since it looks like an ordinary browser to the site. " +
			"A security key or passkey that a page asks for is offered to the owner in the view and answered by their own browser and key, " +
			"if that browser has been set up for it (the view says so when it has not); a password manager extension in the session answers " +
			"passkeys itself, and every view has a button that opens it, to unlock it. Without either, the request is the session Chrome's own dialog, " +
			"which no view can show: if a sign-in stalls on one, start again with disable_passkeys=true so the site offers its other methods. " +
			"The link expires; ask again for a new one." + viewInChat,
		Annotations: acts("Live-view link"),
		Meta:        a.app.toolMeta("session_view"),
	}, a.sessionView)

	// ---- identities ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "identity_list",
		Description: "The saved identities: profiles logged in as particular users, usable with session_start identity=<name>.",
		Annotations: readOnly("List identities"),
	}, a.identityList)
	mcp.AddTool(s, &mcp.Tool{
		Name: "identity_save",
		Description: "Snapshot a session's profile as a named identity, so future sessions can start logged in as it. " +
			"Do this after the owner has signed in through session_view (or to refresh an identity's cookies after using it). " +
			"The session's Chrome restarts around the copy; its tabs come back.",
		Annotations: acts("Save an identity"),
	}, a.identitySave)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "identity_share",
		InputSchema: identityShareSchema(),
		Description: "Make identities share one living sign-in for a site (Google by default), when the owner asks for it. " +
			"An identity is a snapshot, so a site that keeps rotating its sign-in cookies asks the owner to sign in again every so often, " +
			"and a sign-in on one device's identity does nothing for another's. Identities that share a sign-in keep those sites' cookies " +
			"in one jar on this server instead: every session started from any of them begins with the newest, and running ones trade " +
			"changes twice a minute, so signing in (or re-authenticating) in one session carries to the rest, on whichever device or node. " +
			"Only the named sites' cookies are shared; the rest of each profile stays its own. With no arguments, lists what is shared.",
		Annotations: acts("Share a sign-in between identities"),
	}, a.identityShare)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "identity_delete",
		Description: "Delete a saved identity. Sessions already started from it are unaffected.",
		Annotations: destructive("Delete an identity"),
	}, a.identityDelete)

	// ---- session files ----
	mcp.AddTool(s, &mcp.Tool{
		Name: "file_put",
		Description: "Put a file on a session so a page can be given it later: send the bytes as base64 (content) or as plain text (text), " +
			"under the name the site should see. browser_upload then hands it to a page's file picker. " +
			"The file belongs to the session — it survives parking and is deleted with it, and never becomes part of an identity. " +
			"Base64 is expensive, so this is the road for small files: anything the session can download is already free (it appears " +
			"in file_list by itself), and file_upload_url is the road for a file on someone's machine.",
		Annotations: acts("Put a file on a session"),
	}, a.filePut)
	mcp.AddTool(s, &mcp.Tool{
		Name: "file_upload_url",
		Description: "A link for sending files to this session over ordinary HTTP, for bytes you do not have and should not carry: " +
			"give it to the owner and they drop the file on the page it serves, or use it from a shell (curl -T file URL/name). " +
			"It is short-lived, works for one session, and whoever holds it can put files there — so send it to the owner, not to a page. " +
			"What lands appears in file_list like anything else.",
		Annotations: acts("Get an upload link"),
	}, a.fileUploadURL)
	mcp.AddTool(s, &mcp.Tool{
		Name: "file_list",
		Description: "The files a session holds, with their sizes and the type a site will infer from each name — both the ones put there " +
			"and the ones Chrome downloaded while the session browsed, which browser_upload can hand to a page just the same.",
		Annotations: readOnly("List session files"),
	}, a.fileList)
	mcp.AddTool(s, &mcp.Tool{
		Name: "file_delete",
		Description: "Delete one of a session's files, put or downloaded. A page given the file holds a reference to it, not a copy, so " +
			"delete it once the upload has gone through rather than before.",
		Annotations: destructive("Delete a session file"),
	}, a.fileDelete)

	// ---- browser ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_navigate",
		Description: "Go to a URL in the current (or given) tab and wait for it to load. Returns where you ended up and a screenshot.",
		Annotations: acts("Navigate"),
	}, a.navigate)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_history",
		Description: "Go back, go forward, or reload.",
		Annotations: acts("Back / forward / reload"),
	}, a.history)
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_snapshot",
		Description: "List the page's interactive elements (links, buttons, fields, headings…) with a ref each (e12), role, label, " +
			"value and position. Refs are what browser_click / browser_type / browser_select take; they are renumbered on every " +
			"snapshot and cleared by navigation, so re-snapshot after the page changes. Text only unless screenshot/labels is set.",
		Annotations: readOnly("Snapshot the page"),
	}, a.snapshot)
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_screenshot",
		Description: "See the page: the viewport (default), the whole page, or one element. labels=true overlays the refs from the " +
			"last browser_snapshot so you can match what you see to what you can click.",
		Annotations: readOnly("Screenshot"),
	}, a.screenshot)
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_click",
		Description: "Click an element — by ref (from browser_snapshot), by visible text, by CSS selector — or at viewport coordinates. " +
			"The session's one mouse pointer moves there as a hand moves it, scrolling the element into view with swipes if it is off screen, " +
			"and clicks a random point on it (an exact point when given coordinates), so the page sees a person's mouse.",
		Annotations: acts("Click"),
	}, a.click)
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_type",
		Description: "Type text into a field: clicks it (ref / text / selector), optionally clears it, types, and optionally presses Enter. " +
			"Without a target, types into whatever is focused. Typed key by key at a person's pace, about seven keys a second; " +
			fmt.Sprintf("text longer than %d characters goes in at once, as pasted.", typeMax),
		Annotations: acts("Type"),
	}, a.typeText)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_press",
		Description: "Press a key, with modifiers: Enter, Tab, Escape, ArrowDown, Backspace, Control+a, Shift+Tab, F5… The modifiers are pressed as keys of their own. On device=mac, ⌘ shortcuts are Meta (Meta+a selects all).",
		Annotations: acts("Press a key"),
	}, a.press)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_hover",
		Description: "Move the mouse over an element (or a point), for menus and tooltips that open on hover. The pointer stays there for the next action.",
		Annotations: acts("Hover"),
	}, a.hover)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_scroll",
		Description: "Scroll the page (or the element under the target) with trackpad-like swipes of the wheel; or scroll an element into view by giving it as the target with no direction.",
		Annotations: acts("Scroll"),
	}, a.scroll)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_select",
		Description: "Choose an option in a <select> drop-down, by value or visible text. Custom drop-downs are clicked like anything else.",
		Annotations: acts("Select an option"),
	}, a.selectOption)
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_upload",
		Description: "Give the page files from this session (file_list shows them: put there, or downloaded by the browser) exactly as a " +
			"person choosing them in the file dialog would: " +
			"the input is filled and the page's change handlers run. Target the file input by ref/selector/text — a hidden one behind a " +
			"styled button is fine, it is never really clicked — or target the upload button itself and the file chooser it opens is caught. " +
			"With no target, the page's only file input is used.",
		Annotations: acts("Upload files to the page"),
	}, a.upload)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_wait",
		Description: "Wait for something: a number of milliseconds, an element to appear (or disappear), text to appear, or the URL to change.",
		Annotations: readOnly("Wait"),
	}, a.wait)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_read",
		Description: "The page's rendered text (or one element's), as a person would read it. Cheap; no screenshot.",
		Annotations: readOnly("Read the page text"),
	}, a.read)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_evaluate",
		Description: "Run JavaScript in the page and get the result back as JSON. For reading data out of the page or doing what the other tools cannot.",
		Annotations: acts("Run JavaScript"),
	}, a.evaluate)
	mcp.AddTool(s, &mcp.Tool{
		Name: "browser_fingerprint",
		Description: "What the page's scripts see of the device: user agent and client hints, navigator.platform, languages, time zone, " +
			"screen and window, GPU strings, which fonts are installed, and the same from a worker. For checking what a device profile, " +
			"timezone or locale presents to a site.",
		Annotations: readOnly("Device fingerprint"),
	}, a.fingerprint)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_console",
		Description: "Console messages and uncaught exceptions the tab has logged since the session started (or since the last clear).",
		Annotations: readOnly("Console log"),
	}, a.console)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_tabs",
		Description: "The session's open tabs with their aliases (t1, t2…), URLs and titles; the current one marked.",
		Annotations: readOnly("List tabs"),
	}, a.tabs)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_tab_new",
		Description: "Open a new tab (optionally at a URL) and make it current.",
		Annotations: acts("New tab"),
	}, a.tabNew)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_tab_select",
		Description: "Make a tab the current one (and bring it to the front).",
		Annotations: acts("Switch tab"),
	}, a.tabSelect)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "browser_tab_close",
		Description: "Close a tab.",
		Annotations: acts("Close tab"),
	}, a.tabClose)

	// ---- devtools passthrough ----
	if a.mgr.cfg.DevToolsMCP != "" {
		mcp.AddTool(s, &mcp.Tool{
			Name: "devtools_tools",
			Description: "The tools of Google's chrome-devtools-mcp, attached to this session's Chrome: network requests, performance " +
				"traces, emulation (network/CPU throttling, geolocation…), and its own page tools. Read their schemas here, then devtools_call.",
			Annotations: readOnly("DevTools MCP tools"),
		}, a.devtoolsTools)
		mcp.AddTool(s, &mcp.Tool{
			Name: "devtools_call",
			Description: "Call one chrome-devtools-mcp tool on this session's Chrome, with its arguments. Page-scoped tools take a pageId " +
				"from its list_pages; leave it out and the call goes to this session's current tab. The result is passed through as-is.",
			Annotations: acts("DevTools MCP call"),
		}, a.devtoolsCall)
	}
}

// ---- session tools ----

func (a *mcpApp) sessionStart(ctx context.Context, req *mcp.CallToolRequest, in sessionStartIn) (*mcp.CallToolResult, any, error) {
	o := startOptions{Mode: in.Mode, Identity: in.Identity, Label: in.Label, Device: in.Device, Timezone: in.Timezone, Locale: in.Locale, Exit: in.Exit,
		NoPasskeys: in.DisablePasskeys, Extensions: in.Extensions}
	if in.Viewport != "" {
		w, h, err := parseViewport(in.Viewport)
		if err != nil {
			return nil, nil, err
		}
		o.Width, o.Height = w, h
	}
	s, err := a.mgr.start(ctx, o)
	if err != nil {
		return nil, nil, err
	}
	r := &result{}
	r.addf("started session %s (%s, %dx%d%s%s)", s.meta.ID, s.meta.Mode, s.meta.Width, s.meta.Height, identitySuffix(s.meta.Identity), s.meta.deviceSuffix())
	if s.meta.Device != "" {
		if d, err := lookupDevice(s.meta.Device); err == nil {
			r.addf("sites see %s.", d.Description)
		}
	}
	if s.meta.Exit != "" {
		r.addf("its traffic leaves through exit %s, so sites see that address. If the exit goes down, pages fail to load; they are never loaded directly instead.", s.meta.Exit)
	}
	if s.meta.NoPasskeys {
		r.addf("passkeys and security keys are hidden from sites in this session: a sign-in will offer its other methods.")
	}
	if s.meta.Identity != "" {
		if im, err := a.mgr.identities.get(s.meta.Identity); err == nil && im.Device != "" && im.Device != s.meta.deviceName() {
			r.addf("identity %s was saved from a %s session: its cookies and site storage came along, its saved passwords did not, "+
				"and a site may see this as a sign-in from a new device.", im.Name, im.Device)
		}
	}
	if name, domains := a.mgr.shared.forIdentity(s.meta.Identity); name != "" {
		r.addf("identity %s shares the sign-in %q: this session began with the newest cookies any session has had for %s, and keeps them in step while it runs.",
			s.meta.Identity, name, strings.Join(domains, ", "))
	}
	if s.meta.Mode == modeHeadful {
		r.addf("session_view gives a person a live view of this browser.")
	}
	if len(s.carried) > 0 {
		state := "on, and signed in to what they were"
		if !s.waitExtensions(ctx) {
			state = "still being installed on the node, which can take a minute or two; a page opened before that has to be reloaded for them to work in it"
		}
		r.addf("extensions (%s): part of the identity, %s. "+
			"A password manager starts locked: the owner unlocks it with its button at the live view (session_view).", strings.Join(s.carried, ", "), state)
	}
	if fresh := slices.DeleteFunc(slices.Clone(s.meta.Extensions), func(n string) bool { return slices.Contains(s.carried, n) }); len(fresh) > 0 {
		names := strings.Join(fresh, ", ")
		if s.meta.Node != "" {
			r.addf("extensions (%s): Chrome is installing them and they will be on within a minute, each opening its own welcome tab. "+
				"Those tabs, and the buttons the live view has for each extension, are the owner's: give them session_view to sign in to the extension, then identity_save.", names)
		} else {
			if in.URL == "" {
				in.URL = extensionStoreURL(fresh[0])
			}
			r.addf("extensions (%s): the owner installs them at the live view (session_view), with Add to Chrome on each extension's "+
				"Chrome Web Store page and then Chrome's own \"Add extension\" prompt, signs in to the extension there, and identity_save keeps it. "+
				"Do not click through the install yourself.", names)
		}
	}
	if in.URL != "" {
		u, err := normalizeURL(in.URL)
		if err != nil {
			return nil, nil, err
		}
		if extensionPage(u) {
			return nil, nil, errExtensionPage
		}
		err = a.mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, s *session, t *tab) error {
			if err := navigate(ctx, t, u, 30*time.Second); err != nil {
				return err
			}
			return a.finish(ctx, s, t, r, true, screenshotOpts{})
		})
		if err != nil {
			r.addf("opening %s: %v", u, err)
		}
	}
	return a.withView("session_start", r.toolResult(), s), nil, nil
}

func (a *mcpApp) sessionList(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
	var sb strings.Builder
	sessions := a.mgr.list()
	if len(sessions) == 0 {
		sb.WriteString("no sessions; session_start makes one.\n")
	} else {
		fmt.Fprintf(&sb, "%d sessions (most recently used first):\n", len(sessions))
		for _, s := range sessions {
			u, title, state, tabs := s.meta.LastURL, s.meta.LastTitle, s.state(), 0
			if s.mu.TryLock() {
				u, title = s.pageInfo()
				tabs = len(s.tabs)
				s.mu.Unlock()
			} else {
				state += " (busy)"
			}
			fmt.Fprintf(&sb, "- %s  %s, %s, %dx%d", s.meta.ID, state, s.meta.Mode, s.meta.Width, s.meta.Height)
			if s.meta.Identity != "" {
				fmt.Fprintf(&sb, ", identity %s", s.meta.Identity)
			}
			sb.WriteString(s.meta.deviceSuffix())
			if s.meta.Label != "" {
				fmt.Fprintf(&sb, ", %q", s.meta.Label)
			}
			fmt.Fprintf(&sb, "; created %s, last used %s ago", s.meta.Created.Format("Jan 2 15:04"), time.Since(time.Unix(0, s.lastUsed.Load())).Round(time.Second))
			if tabs > 0 {
				fmt.Fprintf(&sb, ", %d tabs", tabs)
			}
			if files, _ := s.listFiles(); len(files) > 0 {
				fmt.Fprintf(&sb, ", %d files (%s)", len(files), fileNameList(files))
			}
			if u != "" {
				fmt.Fprintf(&sb, "\n    at %s — %q", u, title)
			}
			sb.WriteString("\n")
		}
	}
	ids, _ := a.mgr.identities.list()
	if len(ids) > 0 {
		fmt.Fprintf(&sb, "\n%d saved identities: ", len(ids))
		names := make([]string, len(ids))
		for i, m := range ids {
			names[i] = m.Name
		}
		sb.WriteString(strings.Join(names, ", "))
		sb.WriteString("\n")
	}
	cfg := a.mgr.cfg
	fmt.Fprintf(&sb, "\nidle sessions are parked after %s and deleted after %s unused; headful: %v; device profiles: %s (default %s)",
		cfg.IdlePark, cfg.MaxAge, cfg.Xvnc != "", strings.Join(a.mgr.deviceNames(), ", "), defaultDevice)
	return text(sb.String()), nil, nil
}

func (a *mcpApp) sessionResume(ctx context.Context, req *mcp.CallToolRequest, in sessionIn) (*mcp.CallToolResult, any, error) {
	r := &result{}
	var resumed *session
	err := a.mgr.withTab(ctx, in.SessionID, "", func(ctx context.Context, s *session, t *tab) error {
		resumed = s
		r.addf("session %s is running (%d tabs)", s.meta.ID, len(s.tabs))
		return a.finish(ctx, s, t, r, true, screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return a.withView("session_resume", r.toolResult(), resumed), nil, nil
}

func (a *mcpApp) sessionStop(ctx context.Context, req *mcp.CallToolRequest, in sessionIn) (*mcp.CallToolResult, any, error) {
	s, err := a.mgr.get(in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	s.lock(ctx)
	was := s.isRunning()
	s.park()
	s.mu.Unlock()
	a.mgr.views.revokeSession(s.meta.ID)
	if !was {
		return text(fmt.Sprintf("session %s was already parked", s.meta.ID)), nil, nil
	}
	return text(fmt.Sprintf("session %s parked; its profile is kept and session_resume (or any browser tool) brings it back", s.meta.ID)), nil, nil
}

func (a *mcpApp) sessionDelete(ctx context.Context, req *mcp.CallToolRequest, in sessionIn) (*mcp.CallToolResult, any, error) {
	stage(ctx, "deleting the session, once it is free")
	if err := a.mgr.remove(in.SessionID); err != nil {
		return nil, nil, err
	}
	return text(fmt.Sprintf("session %s deleted", in.SessionID)), nil, nil
}

func (a *mcpApp) sessionView(ctx context.Context, req *mcp.CallToolRequest, in sessionIn) (*mcp.CallToolResult, any, error) {
	if a.views == nil {
		return nil, nil, fmt.Errorf("live views are unavailable on this server")
	}
	if a.mgr.cfg.ViewBase == "" {
		return nil, nil, fmt.Errorf("live views need the HTTP transport (serve -http); there is no URL to give out over stdio")
	}
	s, err := a.mgr.running(ctx, in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	s.lock(ctx)
	onDisplay := s.disp != nil
	s.mu.Unlock()
	// A headful session here is on an Xvnc display, shown through noVNC. Any
	// other -- a node's, headful or not, or a headless one here -- has no
	// display, and is shown through a screencast (castview.go).
	if onDisplay && !a.views.available() {
		return nil, nil, fmt.Errorf("live views of headful sessions need noVNC on this server")
	}
	s.touch()
	// One token for the link and for the view in the conversation.
	t := a.ticket(s)
	exp := time.UnixMilli(t.Expires)
	res := text(fmt.Sprintf("Live view of session %s (valid until %s, %s from now):\n%s\n\n"+
		"Anyone with the link can see and control this browser until then. Whatever they log in to stays in the session; "+
		"identity_save keeps it for future sessions. Pasting over the view (Cmd+V on a Mac, Ctrl+V elsewhere) types the viewer's "+
		"own clipboard -- a password from their password manager -- into the field they clicked. A security key or passkey the "+
		"page asks for is offered to the viewer, to answer with their own key (their Chrome needs the one-time setup in the README).",
		s.meta.ID, exp.Format(time.RFC3339), time.Until(exp).Round(time.Minute), t.Link))
	if a.app != nil && a.app.tools["session_view"] {
		res.Meta = mcp.Meta{appMetaKey: t}
	}
	return res, nil, nil
}

// ---- identity tools ----

func (a *mcpApp) identityList(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
	ids, err := a.mgr.identities.list()
	if err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 {
		return text("no saved identities. To make one: session_start mode=headful, session_view for the owner to sign in, then identity_save."), nil, nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d saved identities:\n", len(ids))
	for _, m := range ids {
		fmt.Fprintf(&sb, "- %s  saved %s (%.1f MB)", m.Name, m.Updated.Format("2006-01-02 15:04"), float64(m.Bytes)/1e6)
		if m.Device != "" {
			fmt.Fprintf(&sb, " from a %s session", m.Device)
		}
		if name, _ := a.mgr.shared.forIdentity(m.Name); name != "" {
			fmt.Fprintf(&sb, ", shares the sign-in %q", name)
		}
		if m.Note != "" {
			fmt.Fprintf(&sb, "  %s", m.Note)
		}
		sb.WriteString("\n")
	}
	sb.WriteString(a.sharedList())
	return text(sb.String()), nil, nil
}

// sharedList describes the shared sign-ins, or says nothing when there are none.
func (a *mcpApp) sharedList() string {
	var sb strings.Builder
	for _, g := range a.mgr.shared.list() {
		if len(g.Identities) == 0 {
			fmt.Fprintf(&sb, "\nshared sign-in %q: no identity shares it now (%s)", g.Name, strings.Join(g.Domains, ", "))
		} else {
			fmt.Fprintf(&sb, "\nshared sign-in %q: %s share %s", g.Name, strings.Join(g.Identities, ", "), strings.Join(g.Domains, ", "))
		}
		if g.Cookies == 0 {
			sb.WriteString("; empty until a session of one of them runs")
		} else {
			fmt.Fprintf(&sb, "; %d cookies, last changed %s ago", g.Cookies, time.Since(g.Updated).Round(time.Second))
			if g.UpdatedBy != "" {
				fmt.Fprintf(&sb, " by session %s", g.UpdatedBy)
			}
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

func (a *mcpApp) identityShare(ctx context.Context, req *mcp.CallToolRequest, in identityShareIn) (*mcp.CallToolResult, any, error) {
	st := a.mgr.shared
	name := in.Name
	if name == "" {
		name = sharedDefaultName
	}
	if in.Remove {
		if err := st.remove(name); err != nil {
			return nil, nil, err
		}
		return text(fmt.Sprintf("shared sign-in %q removed; its identities keep their own snapshots, and running sessions stop trading within %s", name, sharedInterval)), nil, nil
	}
	if len(in.Identities) == 0 && len(in.Domains) == 0 {
		if out := a.sharedList(); out != "" {
			return text(strings.TrimLeft(out, "\n")), nil, nil
		}
		return text("no sign-in is shared. identity_share identities=[...] makes those identities share their Google sign-in."), nil, nil
	}
	domains, err := normalizeDomains(in.Domains)
	if err != nil {
		return nil, nil, err
	}
	var ids []string
	for _, id := range in.Identities {
		id = strings.TrimSpace(id)
		if _, err := a.mgr.identities.get(id); err != nil {
			return nil, nil, err
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		// Only the sites are changing.
		for _, g := range st.list() {
			if g.Name == name {
				ids = g.Identities
			}
		}
		if len(ids) == 0 {
			return nil, nil, fmt.Errorf("no shared sign-in %q yet: name the identities that share it", name)
		}
	}
	g, err := st.set(name, ids, domains)
	if err != nil {
		return nil, nil, err
	}
	joined, busy := a.mgr.attachShare(ctx)
	var sb strings.Builder
	fmt.Fprintf(&sb, "shared sign-in %q: %s now share their sign-in for %s.\n", g.Name, strings.Join(g.Identities, ", "), strings.Join(g.Domains, ", "))
	sb.WriteString("Sessions started from them begin with the newest of those sites' cookies and trade changes while they run.")
	if len(g.Cookies) == 0 && joined == 0 {
		sb.WriteString(" The jar is empty: the next session of one of them fills it from its identity, so start with the identity whose sign-in is the freshest.")
	}
	if joined > 0 {
		fmt.Fprintf(&sb, " %d running session(s) joined now.", joined)
	}
	if busy > 0 {
		fmt.Fprintf(&sb, " %d running session(s) are busy and join when next resumed.", busy)
	}
	return text(sb.String()), nil, nil
}

func (a *mcpApp) identitySave(ctx context.Context, req *mcp.CallToolRequest, in identitySaveIn) (*mcp.CallToolResult, any, error) {
	if err := checkIdentityName(in.Name); err != nil {
		return nil, nil, err
	}
	s, err := a.mgr.get(in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	node, err := s.remote()
	if err != nil {
		return nil, nil, err
	}
	s.lock(ctx)
	defer s.mu.Unlock()
	s.touch()
	wasRunning := s.isRunning()
	// Chrome must be closed for its databases to be consistent on disk.
	s.park()
	var m *identityMeta
	if node != nil {
		// A node session's profile is on the node: fetch it beside the
		// cookie jar the park just exported, save the two, and drop the copy.
		os.RemoveAll(s.profileDir())
		if _, err = node.pullProfile(ctx, s.meta.ID, s.profileDir()); err == nil {
			m, err = a.mgr.identities.save(in.Name, in.Note, s.meta.ID, s.meta.deviceName(), s.dir, in.Overwrite)
		}
		os.RemoveAll(s.profileDir())
	} else {
		m, err = a.mgr.identities.save(in.Name, in.Note, s.meta.ID, s.meta.deviceName(), s.dir, in.Overwrite)
	}
	if err == nil {
		// A saved identity is the owner's "this is it": what it holds for
		// the sites of a sign-in it shares is the newest there is.
		if b, rerr := os.ReadFile(filepath.Join(a.mgr.cfg.IdentitiesDir, m.Name, cookiesFile)); rerr == nil {
			var cookies []*network.Cookie
			if json.Unmarshal(b, &cookies) == nil {
				a.mgr.shared.absorb(m.Name, cookies, s.meta.ID)
			}
		}
	}
	var relaunch error
	if wasRunning {
		relaunch = s.launch(ctx)
	}
	if err != nil {
		return nil, nil, err
	}
	msg := fmt.Sprintf("identity %q saved from session %s (%.1f MB); session_start identity=%q starts logged in as it", m.Name, s.meta.ID, float64(m.Bytes)/1e6, m.Name)
	if relaunch != nil {
		msg += fmt.Sprintf("\nthe session did not restart: %v (session_resume to retry)", relaunch)
	}
	return text(msg), nil, nil
}

func (a *mcpApp) identityDelete(ctx context.Context, req *mcp.CallToolRequest, in identityIn) (*mcp.CallToolResult, any, error) {
	if err := a.mgr.identities.remove(in.Name); err != nil {
		return nil, nil, err
	}
	a.mgr.shared.dropIdentity(in.Name)
	return text(fmt.Sprintf("identity %q deleted", in.Name)), nil, nil
}

// ---- session file tools ----

func (a *mcpApp) filePut(ctx context.Context, req *mcp.CallToolRequest, in filePutIn) (*mcp.CallToolResult, any, error) {
	if in.Content != "" && in.Text != "" {
		return nil, nil, errors.New("give the file as content (base64) or as text, not both")
	}
	if in.Overwrite && in.Append {
		return nil, nil, errors.New("overwrite replaces the file and append adds to it; ask for one or the other")
	}
	var data []byte
	switch {
	case in.Content != "":
		b, err := decodeFileContent(in.Content)
		if err != nil {
			return nil, nil, err
		}
		data = b
	case in.Text != "":
		data = []byte(in.Text)
	default:
		return nil, nil, errors.New("give the file's bytes as content (base64) or its text as text")
	}
	s, err := a.mgr.get(in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	// No Chrome needed, and none started: a parked session takes files too.
	s.touch()
	mode := putCreate
	switch {
	case in.Append:
		mode = putAppend
	case in.Overwrite:
		mode = putOverwrite
	}
	f, err := s.putFile(in.Name, data, mode)
	if err != nil {
		return nil, nil, err
	}
	r := &result{}
	typ := ""
	if f.MIME != "" {
		typ = ", " + f.MIME
	}
	if mode == putAppend {
		r.addf("added %s to %q on session %s, now %s%s", humanBytes(int64(len(data))), f.Name, s.meta.ID, humanBytes(f.Size), typ)
		r.addf("the file is whatever has arrived so far; send the next chunk with append=true, and upload it once the last one has landed")
		return text(strings.Join(r.lines, "\n")), nil, nil
	}
	r.addf("put %q on session %s (%s%s)", f.Name, s.meta.ID, humanBytes(f.Size), typ)
	if f.MIME == "" {
		r.addf("note: %q has no extension this server knows, so the site will see a file of no particular type; "+
			"rename it with the extension the site expects if it filters by type", f.Name)
	}
	r.addf("browser_upload files=[%q] hands it to a page's file picker; it is deleted with the session", f.Name)
	return text(strings.Join(r.lines, "\n")), nil, nil
}

func (a *mcpApp) fileList(ctx context.Context, req *mcp.CallToolRequest, in sessionIn) (*mcp.CallToolResult, any, error) {
	s, err := a.mgr.get(in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	files, err := s.listFiles()
	if err != nil {
		return nil, nil, err
	}
	if len(files) == 0 {
		return text(fmt.Sprintf("session %s holds no files. file_put puts one there for a page's file picker, file_upload_url gets a "+
			"link for sending one in, and anything the browser downloads lands here by itself.", s.meta.ID)), nil, nil
	}
	put, err := s.listPutFiles()
	if err != nil {
		return nil, nil, err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "session %s holds %d files:\n", s.meta.ID, len(files))
	for _, f := range files {
		switch {
		case f.Partial:
			fmt.Fprintf(&sb, "- %s — still downloading, %s so far\n", f.Name, humanBytes(f.Size))
		case f.Downloaded:
			fmt.Fprintf(&sb, "- %s, downloaded %s\n", f, f.Modified.Format("Jan 2 15:04"))
		default:
			fmt.Fprintf(&sb, "- %s, put %s\n", f, f.Modified.Format("Jan 2 15:04"))
		}
	}
	fmt.Fprintf(&sb, "%s of the %s a session may be given; downloads are the browser's own and are not counted.\n",
		humanBytes(s.filesTotal(put)), humanBytes(maxSessionFileBytes))
	if shadowed := shadowedDownloads(s, put); len(shadowed) > 0 {
		fmt.Fprintf(&sb, "note: %s was also downloaded, and the put file of that name is what you get; delete it to reach the download.\n",
			strings.Join(quoteAll(shadowed), ", "))
	}
	sb.WriteString("browser_upload gives them to a page's file input; they go when the session does.")
	return text(sb.String()), nil, nil
}

// shadowedDownloads names the downloads a put file of the same name hides,
// so a file the browser fetched is never simply missing from a listing.
func shadowedDownloads(s *session, put []sessionFile) []string {
	downloads, err := s.listDownloads()
	if err != nil || len(downloads) == 0 {
		return nil
	}
	taken := make(map[string]bool, len(put))
	for _, f := range put {
		taken[f.Name] = true
	}
	var out []string
	for _, f := range downloads {
		if taken[f.Name] {
			out = append(out, f.Name)
		}
	}
	return out
}

func (a *mcpApp) fileUploadURL(ctx context.Context, req *mcp.CallToolRequest, in uploadURLIn) (*mcp.CallToolResult, any, error) {
	if a.mgr.cfg.ViewBase == "" {
		return nil, nil, errors.New("upload links need the HTTP transport (serve -http); there is no URL to give out over stdio")
	}
	s, err := a.mgr.get(in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	if in.Name != "" {
		if err := checkFileName(in.Name); err != nil {
			return nil, nil, err
		}
	}
	// A parked session takes files as happily as a running one, so nothing
	// is started here.
	s.touch()
	tok, exp := a.mgr.uploads.issue(s.meta.ID, in.Name)
	u := fmt.Sprintf("%s/upload/%s/", a.mgr.cfg.ViewBase, tok)
	r := &result{}
	r.addf("Upload link for session %s (valid until %s, %s from now):", s.meta.ID, exp.Format(time.RFC3339), time.Until(exp).Round(time.Minute))
	r.addf("%s", u)
	r.addf("")
	if in.Name != "" {
		r.addf("Opening it gives a page to drop %q on. From a shell: curl -T <file> %s%s", in.Name, u, in.Name)
	} else {
		r.addf("Opening it gives a page to drop files on. From a shell: curl -T report.pdf %sreport.pdf", u)
	}
	r.addf("Up to %s a file. What lands shows up in file_list, and browser_upload hands it to a page.", humanBytes(maxFileBytes))
	r.addf("Anyone with the link can put files on this session until it expires, so give it to the owner rather than to a site.")
	return text(strings.Join(r.lines, "\n")), nil, nil
}

func (a *mcpApp) fileDelete(ctx context.Context, req *mcp.CallToolRequest, in fileNameIn) (*mcp.CallToolResult, any, error) {
	s, err := a.mgr.get(in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	s.touch()
	if err := s.deleteFile(in.Name); err != nil {
		return nil, nil, err
	}
	return text(fmt.Sprintf("deleted %q from session %s", in.Name, s.meta.ID)), nil, nil
}

// ---- browser tools ----

// finish appends the location header, side notes and (if wanted) a
// screenshot to a result.
func (a *mcpApp) finish(ctx context.Context, s *session, t *tab, r *result, shot bool, o screenshotOpts) error {
	r.lines = append([]string{s.header(ctx, t)}, r.lines...)
	callWhere(ctx, t.alias, s.meta.LastURL)
	s.footer(r, t)
	if !shot {
		return nil
	}
	img, mime, err := screenshot(ctx, t, o)
	if err != nil {
		r.addf("(no screenshot: %v)", err)
		return nil
	}
	r.image, r.mime = img, mime
	return nil
}

func (a *mcpApp) navigate(ctx context.Context, req *mcp.CallToolRequest, in navigateIn) (*mcp.CallToolResult, any, error) {
	u, err := normalizeURL(in.URL)
	if err != nil {
		return nil, nil, err
	}
	if extensionPage(u) {
		return nil, nil, errExtensionPage
	}
	timeout := 30 * time.Second
	if in.TimeoutMs > 0 {
		timeout = time.Duration(in.TimeoutMs) * time.Millisecond
	}
	r := &result{}
	err = a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		if err := navigate(ctx, t, u, timeout); err != nil {
			return err
		}
		return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) history(ctx context.Context, req *mcp.CallToolRequest, in historyIn) (*mcp.CallToolResult, any, error) {
	var action chromedp.Action
	switch strings.ToLower(in.Action) {
	case "back":
		action = chromedp.NavigateBack()
	case "forward":
		action = chromedp.NavigateForward()
	case "reload":
		action = chromedp.Reload()
	default:
		return nil, nil, fmt.Errorf("action %q: want back, forward or reload", in.Action)
	}
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		nctx, cancel := context.WithTimeout(t.ctx, 30*time.Second)
		err := chromedp.Run(nctx, action)
		cancel()
		if err != nil && nctx.Err() == nil {
			return fmt.Errorf("%s: %w", in.Action, err)
		}
		settle(ctx, t, 3*time.Second)
		r.addf("%s done", in.Action)
		return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) snapshot(ctx context.Context, req *mcp.CallToolRequest, in snapshotIn) (*mcp.CallToolResult, any, error) {
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		snap, err := snapshot(ctx, t, in.Max, in.ViewportOnly)
		if err != nil {
			return err
		}
		r.lines = append(r.lines, snap.render(!in.ViewportOnly))
		shot := in.Labels || (in.Screenshot != nil && *in.Screenshot)
		return a.finish(ctx, s, t, r, shot, screenshotOpts{Labels: in.Labels})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) screenshot(ctx context.Context, req *mcp.CallToolRequest, in screenshotIn) (*mcp.CallToolResult, any, error) {
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		o := screenshotOpts{FullPage: in.FullPage, Format: in.Format, Quality: in.Quality, Scale: in.Scale, Labels: in.Labels}
		if !in.targetSpec.empty() {
			res, err := s.reach(ctx, t, in.targetSpec)
			if err != nil {
				return err
			}
			// The element sits in the viewport after reach scrolled it there.
			box := res.Box
			pad := 8
			box[0] -= pad
			box[1] -= pad
			box[2] += 2 * pad
			box[3] += 2 * pad
			o.Clip = &box
			o.FullPage = false
			r.addf("element %s", res.describe())
		}
		return a.finish(ctx, s, t, r, true, o)
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func parseModifiers(spec string) (input.Modifier, error) {
	var mods input.Modifier
	if strings.TrimSpace(spec) == "" {
		return 0, nil
	}
	_, m, err := parseKey(spec + "+a")
	if err != nil {
		return 0, err
	}
	mods = m &^ input.ModifierShift
	if strings.Contains(strings.ToLower(spec), "shift") {
		mods |= input.ModifierShift
	}
	return mods, nil
}

func (a *mcpApp) click(ctx context.Context, req *mcp.CallToolRequest, in clickIn) (*mcp.CallToolResult, any, error) {
	mods, err := parseModifiers(in.Modifiers)
	if err != nil {
		return nil, nil, err
	}
	if _, _, err := mouseButton(in.Button); err != nil {
		return nil, nil, err
	}
	count := 1
	if in.Double {
		count = 2
	}
	r := &result{}
	err = a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		var x, y float64
		var what string
		if in.X != nil && in.Y != nil {
			x, y = *in.X, *in.Y
			what = fmt.Sprintf("(%g, %g)", x, y)
			if err := s.moveTo(ctx, t, pt{x, y}, 0); err != nil {
				return fmt.Errorf("click: %w", err)
			}
		} else {
			res, err := s.pointAt(ctx, t, in.targetSpec)
			if err != nil {
				return err
			}
			x, y, what = res.X, res.Y, res.describe()
		}
		before := len(s.tabs)
		if err := s.press(ctx, t, in.Button, count, mods); err != nil {
			return fmt.Errorf("click: %w", err)
		}
		time.Sleep(300 * time.Millisecond)
		settle(ctx, t, 5*time.Second)
		verb := "clicked"
		if in.Double {
			verb = "double-clicked"
		}
		r.addf("%s %s at (%.0f, %.0f)", verb, what, x, y)
		if err := s.syncTabs(ctx); err == nil && len(s.tabs) > before {
			r.addf("a new tab opened (browser_tabs lists it; browser_tab_select to switch)")
		}
		return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) typeText(ctx context.Context, req *mcp.CallToolRequest, in typeIn) (*mcp.CallToolResult, any, error) {
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		if !in.targetSpec.empty() {
			res, err := s.pointAt(ctx, t, in.targetSpec)
			if err != nil {
				return err
			}
			if err := s.press(ctx, t, "left", 1, 0); err != nil {
				return fmt.Errorf("focusing %s: %w", res.describe(), err)
			}
			r.addf("into %s", res.describe())
			// The hand goes from the mouse to the keyboard.
			if err := sleepCtx(ctx, uniformDur(s.rand(), 250*time.Millisecond, 600*time.Millisecond)); err != nil {
				return err
			}
		}
		if in.Clear {
			if err := s.clearFocused(ctx, t, in.targetSpec); err != nil {
				return fmt.Errorf("clearing: %w", err)
			}
		}
		if in.Text != "" {
			pasted, err := s.typeKeys(ctx, t, in.Text)
			if err != nil {
				return fmt.Errorf("typing: %w", err)
			}
			if pasted {
				r.addf("pasted %q (longer than %d characters is pasted, not typed)", truncate(in.Text, 200), typeMax)
			} else {
				r.addf("typed %q", truncate(in.Text, 200))
			}
		}
		if in.Submit {
			if err := sleepCtx(ctx, uniformDur(s.rand(), 200*time.Millisecond, 600*time.Millisecond)); err != nil {
				return err
			}
			if err := s.pressChord(ctx, t, kb.Keys['\r'], 0, 1); err != nil {
				return fmt.Errorf("pressing Enter: %w", err)
			}
			r.addf("pressed Enter")
			time.Sleep(300 * time.Millisecond)
			settle(ctx, t, 5*time.Second)
		}
		return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) press(ctx context.Context, req *mcp.CallToolRequest, in pressIn) (*mcp.CallToolResult, any, error) {
	k, mods, err := parseKey(in.Key)
	if err != nil {
		return nil, nil, err
	}
	n := in.Repeat
	if n <= 0 {
		n = 1
	}
	if n > 100 {
		n = 100
	}
	r := &result{}
	err = a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		if err := s.pressChord(ctx, t, k, mods, n); err != nil {
			return fmt.Errorf("pressing %s: %w", in.Key, err)
		}
		time.Sleep(200 * time.Millisecond)
		settle(ctx, t, 5*time.Second)
		if n > 1 {
			r.addf("pressed %s ×%d", in.Key, n)
		} else {
			r.addf("pressed %s", in.Key)
		}
		return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) hover(ctx context.Context, req *mcp.CallToolRequest, in hoverIn) (*mcp.CallToolResult, any, error) {
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		var x, y float64
		var what string
		if in.X != nil && in.Y != nil {
			x, y = *in.X, *in.Y
			what = fmt.Sprintf("(%g, %g)", x, y)
			if err := s.moveTo(ctx, t, pt{x, y}, 0); err != nil {
				return fmt.Errorf("hover: %w", err)
			}
		} else {
			res, err := s.pointAt(ctx, t, in.targetSpec)
			if err != nil {
				return err
			}
			x, y, what = res.X, res.Y, res.describe()
		}
		time.Sleep(300 * time.Millisecond)
		r.addf("hovering %s at (%.0f, %.0f)", what, x, y)
		return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) scroll(ctx context.Context, req *mcp.CallToolRequest, in scrollIn) (*mcp.CallToolResult, any, error) {
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		w, h, err := viewportSize(ctx, t)
		if err != nil {
			return err
		}
		targeted := !in.targetSpec.empty()
		if targeted {
			if in.Direction == "" {
				res, err := s.reach(ctx, t, in.targetSpec)
				if err != nil {
					return err
				}
				r.addf("scrolled %s into view", res.describe())
				return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
			}
			// Scrolling inside it: the pointer goes over it first.
			if _, err := s.pointAt(ctx, t, in.targetSpec); err != nil {
				return err
			}
		}
		amount := float64(in.Amount)
		dir := strings.ToLower(in.Direction)
		if dir == "" {
			dir = "down"
		}
		var dx, dy float64
		switch dir {
		case "down":
			if amount == 0 {
				amount = float64(h) * 0.8
			}
			dy = amount
		case "up":
			if amount == 0 {
				amount = float64(h) * 0.8
			}
			dy = -amount
		case "right":
			if amount == 0 {
				amount = float64(w) * 0.8
			}
			dx = amount
		case "left":
			if amount == 0 {
				amount = float64(w) * 0.8
			}
			dx = -amount
		default:
			return fmt.Errorf("direction %q: want up, down, left or right", in.Direction)
		}
		if targeted {
			err = s.wheel(ctx, t, dx, dy)
		} else {
			dx, dy, err = s.scrollPage(ctx, t, dx, dy)
			amount = math.Abs(dx + dy) // one of them is 0
		}
		if err != nil {
			return fmt.Errorf("scroll: %w", err)
		}
		time.Sleep(200 * time.Millisecond) // lazy loads
		var pos [2]int
		evalJSON(ctx, t, "[Math.round(scrollX), Math.round(scrollY)]", &pos)
		r.addf("scrolled %s by %.0f px; page now at (%d, %d)", dir, amount, pos[0], pos[1])
		return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) selectOption(ctx context.Context, req *mcp.CallToolRequest, in selectIn) (*mcp.CallToolResult, any, error) {
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		if in.targetSpec.empty() {
			return fmt.Errorf("give the <select> as ref, selector or text")
		}
		// The pointer goes to it, as a hand does to choose. Not clicked: that
		// opens the browser's own list, which pages never see. A select a
		// custom drop-down hides is chosen all the same.
		s.pointAt(ctx, t, in.targetSpec)
		var res struct {
			Error    string `json:"error"`
			Selected string `json:"selected"`
			Value    string `json:"value"`
		}
		if err := evalJSON(ctx, t, jsCall("selectOption", in.targetSpec, in.Value), &res); err != nil {
			return fmt.Errorf("select: %w", err)
		}
		if res.Error != "" {
			return fmt.Errorf("%s", res.Error)
		}
		time.Sleep(200 * time.Millisecond)
		settle(ctx, t, 3*time.Second)
		r.addf("selected %q (value %q) in %s", res.Selected, res.Value, in.targetSpec)
		return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) upload(ctx context.Context, req *mcp.CallToolRequest, in uploadIn) (*mcp.CallToolResult, any, error) {
	if len(in.Files) == 0 {
		return nil, nil, errors.New("give the name of at least one file put on the session with file_put (file_list shows them)")
	}
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		paths, err := s.filePaths(in.Files)
		if err != nil {
			return err
		}
		what := fmt.Sprintf("%d files (%s)", len(paths), strings.Join(in.Files, ", "))
		if len(paths) == 1 {
			what = strconv.Quote(in.Files[0])
		}
		info, err := findFileTarget(ctx, t, in.targetSpec)
		if err != nil {
			return err
		}
		switch info.Mode {
		case "input":
			if info.Disabled {
				return fmt.Errorf("%s is disabled; the page has to enable it first", info.describe())
			}
			if !info.Multiple && len(paths) > 1 {
				return fmt.Errorf("%s takes one file at a time (no multiple attribute); upload them one by one", info.describe())
			}
			if err := setFilesOnElement(ctx, t, paths); err != nil {
				return fmt.Errorf("giving the files to %s: %w", info.describe(), err)
			}
			r.addf("gave %s to %s", what, info.describe())
		case "chooser":
			res, err := s.pointAt(ctx, t, in.targetSpec)
			if err != nil {
				return err
			}
			r.addf("%s is no file input, so its file chooser was caught instead", res.describe())
			if err := setFilesViaChooser(ctx, t, paths, func() error {
				return s.press(ctx, t, "left", 1, 0)
			}); err != nil {
				return err
			}
			r.addf("clicked it and gave the chooser %s", what)
		default:
			return fmt.Errorf("unexpected file target mode %q", info.Mode)
		}
		time.Sleep(300 * time.Millisecond)
		settle(ctx, t, 5*time.Second)
		if have := fileInputContents(ctx, t); len(have) > 0 {
			r.addf("the input now holds: %s", strings.Join(have, "; "))
		}
		// A site that filters by accept ignores what does not match, which
		// looks exactly like nothing having happened.
		if info.Accept != "" {
			var wrong []string
			for _, n := range in.Files {
				if !acceptsFile(info.Accept, n) {
					wrong = append(wrong, n)
				}
			}
			if len(wrong) > 0 {
				r.addf("note: the input accepts %q, which does not cover %s — the page may ignore it", info.Accept, strings.Join(wrong, ", "))
			}
		}
		r.addf("the page has the files now; whatever it does next (a submit button, an auto-upload) still has to happen")
		return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) wait(ctx context.Context, req *mcp.CallToolRequest, in waitIn) (*mcp.CallToolResult, any, error) {
	timeout := 10 * time.Second
	if in.TimeoutMs > 0 {
		timeout = time.Duration(in.TimeoutMs) * time.Millisecond
	}
	if timeout > 2*time.Minute {
		timeout = 2 * time.Minute
	}
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		if in.Ms > 0 {
			d := time.Duration(in.Ms) * time.Millisecond
			if d > 2*time.Minute {
				d = 2 * time.Minute
			}
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return ctx.Err()
			}
			r.addf("waited %s", d)
		}
		if in.Selector != "" || in.Text != "" || in.URLContains != "" {
			msg, err := waitFor(ctx, t, waitSpec{Selector: in.Selector, Text: in.Text, URLContains: in.URLContains, Gone: in.Gone}, timeout)
			if err != nil {
				r.addf("wait: %v", err)
			} else {
				r.addf("%s", msg)
			}
		} else if in.Ms == 0 {
			return fmt.Errorf("give ms, or one of selector, text, url_contains")
		}
		return a.finish(ctx, s, t, r, in.wantShot(), screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) read(ctx context.Context, req *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, any, error) {
	max := in.MaxChars
	if max <= 0 {
		max = 20000
	}
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		tr, err := readText(ctx, t, in.Selector, max)
		if err != nil {
			return err
		}
		r.addf("%s — %q (%d chars%s)\n", tr.URL, tr.Title, tr.Total, map[bool]string{true: ", truncated", false: ""}[tr.Truncated])
		r.lines = append(r.lines, tr.Text)
		s.footer(r, t)
		if in.Screenshot != nil && *in.Screenshot {
			if img, mime, err := screenshot(ctx, t, screenshotOpts{}); err == nil {
				r.image, r.mime = img, mime
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) evaluate(ctx context.Context, req *mcp.CallToolRequest, in evaluateIn) (*mcp.CallToolResult, any, error) {
	timeout := 15 * time.Second
	if in.TimeoutMs > 0 {
		timeout = time.Duration(in.TimeoutMs) * time.Millisecond
	}
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		out, err := evaluate(ctx, t, in.Expression, timeout)
		if err != nil {
			return err
		}
		r.lines = append(r.lines, truncate(out, 50000))
		s.footer(r, t)
		if in.Screenshot != nil && *in.Screenshot {
			if img, mime, err := screenshot(ctx, t, screenshotOpts{}); err == nil {
				r.image, r.mime = img, mime
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) fingerprint(ctx context.Context, req *mcp.CallToolRequest, in tabIn) (*mcp.CallToolResult, any, error) {
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		out, err := evaluate(ctx, t, fingerprintScript, 20*time.Second)
		if err != nil {
			return err
		}
		r.addf("session %s%s", s.meta.ID, s.meta.deviceSuffix())
		r.lines = append(r.lines, out)
		if strings.Contains(out, `"userAgentData": null`) {
			r.addf("note: navigator.userAgentData (the client hints) is only exposed on https pages; navigate to one to see it")
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) console(ctx context.Context, req *mcp.CallToolRequest, in consoleIn) (*mcp.CallToolResult, any, error) {
	var out string
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		out = t.consoleText(in.Clear, in.Levels)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return text(out), nil, nil
}

func (a *mcpApp) tabs(ctx context.Context, req *mcp.CallToolRequest, in sessionIn) (*mcp.CallToolResult, any, error) {
	s, err := a.mgr.running(ctx, in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	s.lock(ctx)
	defer s.mu.Unlock()
	s.touch()
	if err := s.syncTabs(ctx); err != nil {
		return nil, nil, err
	}
	out, err := s.tabList(ctx)
	if err != nil {
		return nil, nil, err
	}
	return text(out), nil, nil
}

func (a *mcpApp) tabNew(ctx context.Context, req *mcp.CallToolRequest, in tabNewIn) (*mcp.CallToolResult, any, error) {
	u := "about:blank"
	if in.URL != "" {
		var err error
		if u, err = normalizeURL(in.URL); err != nil {
			return nil, nil, err
		}
		if extensionPage(u) {
			return nil, nil, errExtensionPage
		}
	}
	s, err := a.mgr.running(ctx, in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	s.lock(ctx)
	defer s.mu.Unlock()
	s.touch()
	if err := s.syncTabs(ctx); err != nil {
		return nil, nil, err
	}
	t, err := s.newTab(ctx, "about:blank")
	if err != nil {
		return nil, nil, err
	}
	s.focus(ctx, t)
	r := &result{}
	r.addf("opened tab %s", t.alias)
	if u != "about:blank" {
		if err := navigate(ctx, t, u, 30*time.Second); err != nil {
			r.addf("%v", err)
		}
	}
	if err := a.finish(ctx, s, t, r, true, screenshotOpts{}); err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) tabSelect(ctx context.Context, req *mcp.CallToolRequest, in tabRefIn) (*mcp.CallToolResult, any, error) {
	r := &result{}
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		if err := s.bringToFront(ctx, t); err != nil {
			return err
		}
		r.addf("tab %s is current", t.alias)
		return a.finish(ctx, s, t, r, true, screenshotOpts{})
	})
	if err != nil {
		return nil, nil, err
	}
	return r.toolResult(), nil, nil
}

func (a *mcpApp) tabClose(ctx context.Context, req *mcp.CallToolRequest, in tabRefIn) (*mcp.CallToolResult, any, error) {
	var out string
	err := a.mgr.withTab(ctx, in.SessionID, in.Tab, func(ctx context.Context, s *session, t *tab) error {
		alias := t.alias
		if err := s.closeTab(ctx, t); err != nil {
			return err
		}
		out = fmt.Sprintf("closed tab %s; %d tabs remain", alias, len(s.tabs))
		if cur, ok := s.tabs[s.current]; ok {
			out += fmt.Sprintf(", current is %s", cur.alias)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return text(out), nil, nil
}

// ---- devtools passthrough ----

// devtoolsFor returns the session's passthrough client (started on first
// use) and the URL of its current tab, for routing page-scoped calls.
func (a *mcpApp) devtoolsFor(ctx context.Context, sessionID string) (*devtoolsClient, string, error) {
	s, err := a.mgr.running(ctx, sessionID)
	if err != nil {
		return nil, "", err
	}
	s.lock(ctx)
	defer s.mu.Unlock()
	s.touch()
	if s.devtools == nil {
		s.devtools = newDevToolsClient(s.meta.ID, a.mgr.cfg.DevToolsMCP, s.chrome.debugPort(), a.mgr.cfg.DevToolsWait, a.mgr.cfg.Verbose)
		s.devtools.viaExit = s.exit != nil
	}
	s.syncTabs(ctx)
	u, _ := s.pageInfo()
	callWhere(ctx, "", u)
	return s.devtools, u, nil
}

func (a *mcpApp) devtoolsTools(ctx context.Context, req *mcp.CallToolRequest, in sessionIn) (*mcp.CallToolResult, any, error) {
	dc, _, err := a.devtoolsFor(ctx, in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	tools, err := dc.listTools(ctx)
	if err != nil {
		return nil, nil, err
	}
	return text(describeTools(tools)), nil, nil
}

func (a *mcpApp) devtoolsCall(ctx context.Context, req *mcp.CallToolRequest, in devtoolsCallIn) (*mcp.CallToolResult, any, error) {
	if in.Tool == "" {
		return nil, nil, fmt.Errorf("tool is required (devtools_tools lists them)")
	}
	dc, current, err := a.devtoolsFor(ctx, in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	res, err := dc.call(ctx, in.Tool, in.Arguments, current)
	if err != nil {
		return nil, nil, err
	}
	// Pass the content through unchanged; a tool error stays a tool error.
	return &mcp.CallToolResult{Content: res.Content, IsError: res.IsError}, nil, nil
}
