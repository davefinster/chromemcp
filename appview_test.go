package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/input"
	cdplog "github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// appTestServer is the MCP server with the app on, over an in-memory
// transport, and a client connected to it.
func appTestServer(t *testing.T, app *mcpApp) *mcp.ClientSession {
	t.Helper()
	server := newMCPServer(app, nil)
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// What a host reads to find the app: the tool's _meta, the resource and its
// content security policy, and the tool only the app may call.
func TestAppRegistry(t *testing.T) {
	mgr, err := newManager(&managerConfig{
		SessionsDir: filepath.Join(t.TempDir(), "s"), IdentitiesDir: filepath.Join(t.TempDir(), "i"),
		Chrome: "/nonexistent", ViewportW: 1280, ViewportH: 800, ViewBase: "https://chrome.example.com", ViewTTL: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newAppView([]string{"browser_click"}, "https://x.test"); err == nil {
		t.Error("a tool that opens no session was accepted")
	}
	if v, err := newAppView([]string{""}, "https://x.test"); v != nil || err != nil {
		t.Errorf("no tools: %v %v, want no app", v, err)
	}
	if v, _ := newAppView([]string{"session_view"}, ""); v != nil {
		t.Error("an app with nowhere to connect to")
	}
	appv, err := newAppView([]string{"session_view"}, mgr.cfg.ViewBase)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(appv.html, "/*PASTE_JS*/") || !strings.Contains(appv.html, "function chromemcpPaste") {
		t.Error("the page was served without its paste hook")
	}
	cs := appTestServer(t, &mcpApp{mgr: mgr, app: appv})
	ctx := context.Background()

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The app adds one tool, its own, to what the server has without it.
	plain, err := appTestServer(t, &mcpApp{mgr: mgr}).ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != len(plain.Tools)+1 {
		t.Errorf("%d tools with the app and %d without, want one more", len(tools.Tools), len(plain.Tools))
	}
	for _, tool := range plain.Tools {
		if tool.Name == "view_ticket" || tool.Meta["ui"] != nil || strings.Contains(tool.Description, "MCP Apps") {
			t.Errorf("%s speaks of an app the server does not have", tool.Name)
		}
	}
	if res, err := appTestServer(t, &mcpApp{mgr: mgr}).ListResources(ctx, nil); err == nil && len(res.Resources) != 0 {
		t.Errorf("a server without the app lists %d resources", len(res.Resources))
	}
	seen := map[string]bool{}
	for _, tool := range tools.Tools {
		seen[tool.Name] = true
		ui, _ := tool.Meta["ui"].(map[string]any)
		switch tool.Name {
		case "session_view":
			if ui["resourceUri"] != appv.uri || tool.Meta["ui/resourceUri"] != appv.uri {
				t.Errorf("session_view _meta = %v, want the app at %s", tool.Meta, appv.uri)
			}
			if !strings.Contains(tool.Description, "MCP Apps") {
				t.Error("session_view does not say the view also shows in the conversation")
			}
		case "view_ticket":
			if vis, _ := ui["visibility"].([]any); len(vis) != 1 || vis[0] != "app" {
				t.Errorf("view_ticket visibility = %v, want the app alone", ui["visibility"])
			}
		default:
			if tool.Meta["ui"] != nil {
				t.Errorf("%s has a view it was not given: %v", tool.Name, tool.Meta)
			}
		}
	}
	if !seen["view_ticket"] {
		t.Error("view_ticket not registered")
	}

	res, err := cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Resources) != 1 || res.Resources[0].URI != appv.uri || res.Resources[0].MIMEType != appMIME {
		t.Fatalf("resources = %+v", res.Resources)
	}
	// The page, by its address and by an earlier one.
	for _, uri := range []string{appv.uri, "ui://chromemcp/view-000000000000.html"} {
		rr, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Fatalf("%s: %v", uri, err)
		}
		c := rr.Contents[0]
		if c.URI != uri || c.MIMEType != appMIME || !strings.HasPrefix(c.Text, "<!DOCTYPE html>") {
			t.Errorf("%s: %s %s %.40q", uri, c.URI, c.MIMEType, c.Text)
		}
		ui, _ := c.Meta["ui"].(map[string]any)
		csp, _ := ui["csp"].(map[string]any)
		if fmt.Sprint(csp["connectDomains"]) != "[https://chrome.example.com wss://chrome.example.com]" ||
			fmt.Sprint(csp["resourceDomains"]) != "[https://chrome.example.com]" {
			t.Errorf("%s: csp = %v", uri, csp)
		}
	}
	// The page asks the host for nothing but this server.
	for _, bad := range []string{"https://unpkg", "https://cdn", "<script src=", "<link "} {
		if strings.Contains(appv.html, bad) {
			t.Errorf("the page reaches for %q", bad)
		}
	}

	// A ticket for a session that exists, without starting it; none for
	// one that does not.
	s := bareSession(t, mgr, "s-0a1b2c3d", time.Now())
	r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "view_ticket", Arguments: map[string]any{"session_id": s.meta.ID}})
	if err != nil || r.IsError {
		t.Fatalf("view_ticket: %v %+v", err, r)
	}
	var tk viewTicket
	raw, _ := json.Marshal(r.Meta[appMetaKey])
	if err := json.Unmarshal(raw, &tk); err != nil {
		t.Fatal(err)
	}
	if tk.Session != s.meta.ID || tk.State != "parked" || !strings.HasPrefix(tk.Base, "https://chrome.example.com/view/") ||
		strings.Join(tk.Kinds, ",") != "cast" || tk.Expires <= time.Now().UnixMilli() || tk.Issued == 0 {
		t.Errorf("ticket = %+v", tk)
	}
	if sid, ok := mgr.views.lookup(strings.TrimPrefix(tk.Base, "https://chrome.example.com/view/")); !ok || sid != s.meta.ID {
		t.Error("the ticket's token opens nothing")
	}
	if s.isRunningQuick() {
		t.Error("asking for a ticket started the session")
	}
	r, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "view_ticket", Arguments: map[string]any{"session_id": "s-00000000"}})
	if !r.IsError || !strings.Contains(r.Content[0].(*mcp.TextContent).Text, "no session") {
		t.Errorf("a ticket for no session: %+v", r)
	}
}

// noVNC's modules are served to a page of another origin, and nothing else
// of its directory is.
func TestAppAssets(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"vnc.html": "<html></html>", "core/rfb.js": "export default 1;", "vendor/pako/x.js": "export {};", "app/ui.js": "x", "core/secret.txt": "x"} {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)
	}
	mgr, _ := newManager(&managerConfig{SessionsDir: filepath.Join(t.TempDir(), "s"), IdentitiesDir: filepath.Join(t.TempDir(), "i"), Chrome: "/x"})
	h := newViewHandler(mgr, dir)
	get := func(method, p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.serveAppAssets(w, httptest.NewRequest(method, p, nil))
		return w
	}
	w := get("GET", "/app/novnc/core/rfb.js")
	if w.Code != 200 || w.Body.String() != "export default 1;" || w.Header().Get("Access-Control-Allow-Origin") != "*" ||
		!strings.Contains(w.Header().Get("Content-Type"), "javascript") {
		t.Errorf("rfb.js: %d %q %v", w.Code, w.Body.String(), w.Header())
	}
	if w := get("GET", "/app/novnc/vendor/pako/x.js"); w.Code != 200 {
		t.Errorf("vendor: %d", w.Code)
	}
	for _, p := range []string{"/app/novnc/vnc.html", "/app/novnc/app/ui.js", "/app/novnc/core/secret.txt", "/app/novnc/core/../vnc.html", "/app/novnc/core/", "/app/novnc/"} {
		if w := get("GET", p); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, w.Code)
		}
	}
	if w := get("POST", "/app/novnc/core/rfb.js"); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", w.Code)
	}
}

// appTestHost is a page that does a host's half of MCP Apps for one or more
// views: it frames the app's document from another origin, answers its
// handshake, hands it the tool call it belongs to, passes its tool calls on
// to the server, and keeps what it was told. The app's own document, as the
// test serves it, also reports what it shows (appTestProbe).
const appTestHost = `<!doctype html><meta charset="utf-8"><title>host</title>
<body style="margin:0;background:#fff">
<div id="views"></div>
<script>
const APP = %s, INPUT = %s;
window.__log = []; window.__apps = [];
function addView(result) {
  const f = document.createElement('iframe'), idx = window.__apps.length;
  window.__apps.push({});
  f.setAttribute('sandbox', 'allow-scripts allow-same-origin allow-forms');
  f.allow = 'clipboard-write';
  f.style.cssText = 'display:block;border:0;width:600px;height:120px;margin:0';
  f.src = APP;
  document.getElementById('views').append(f);
  const post = m => f.contentWindow.postMessage(m, '*');
  window.addEventListener('message', async e => {
    if (e.source !== f.contentWindow) return;
    const m = e.data;
    if (m && m.__test) { window.__apps[idx] = m.__test; return; }
    if (!m || m.jsonrpc !== '2.0') return;
    window.__log.push({view: idx, method: m.method, params: m.params});
    const reply = r => post({jsonrpc: '2.0', id: m.id, result: r});
    switch (m.method) {
    case 'ui/initialize':
      reply({protocolVersion: '2026-01-26', hostInfo: {name: 'test-host', version: '0'},
        hostCapabilities: {serverTools: {}, openLinks: {}, message: {text: {}}, updateModelContext: {text: {}}},
        hostContext: {theme: 'light', displayMode: 'inline', availableDisplayModes: ['inline', 'fullscreen'],
          containerDimensions: {width: 600, maxHeight: 520}, platform: 'web', styles: {variables: {'--color-text-primary': '#141413'}}}});
      break;
    case 'ui/notifications/initialized':
      post({jsonrpc: '2.0', method: 'ui/notifications/tool-input', params: {arguments: INPUT}});
      post({jsonrpc: '2.0', method: 'ui/notifications/tool-result', params: result});
      break;
    case 'ui/notifications/size-changed': f.style.height = m.params.height + 'px'; break;
    case 'tools/call': reply(await (await fetch('/call', {method: 'POST', body: JSON.stringify(m.params)})).json()); break;
    case 'ui/request-display-mode':
      reply({mode: m.params.mode});
      if (m.params.mode === 'fullscreen') {
        f.style.width = '880px'; f.style.height = '560px';
        post({jsonrpc: '2.0', method: 'ui/notifications/host-context-changed', params: {displayMode: 'fullscreen', containerDimensions: {width: 880, height: 560}}});
      } else {
        f.style.width = '600px';
        post({jsonrpc: '2.0', method: 'ui/notifications/host-context-changed', params: {displayMode: 'inline', containerDimensions: {width: 600, maxHeight: 520}}});
      }
      break;
    case 'ui/message': case 'ui/update-model-context': case 'ui/open-link': reply({}); break;
    default:
      if (m.id !== undefined && m.method) post({jsonrpc: '2.0', id: m.id, error: {code: -32601, message: 'Method not found'}});
    }
  });
}
window.__add = result => addView(result);
window.__do = (idx, cmd) => document.querySelectorAll('iframe')[idx].contentWindow.postMessage({__do: cmd}, '*');
// A point of the remote page, as a point of this one.
window.__at = (idx, x, y) => {
  const r = document.querySelectorAll('iframe')[idx].getBoundingClientRect(), a = window.__apps[idx], s = a.screen;
  const k = Math.min(s.w / a.remote.w, s.h / a.remote.h);
  return {X: r.left + s.x + (s.w - a.remote.w * k) / 2 + x * k, Y: r.top + s.y + (s.h - a.remote.h * k) / 2 + y * k};
};
addView(%s);
</script>`

// appStateJS reads, in a view's own document, what the view shows.
const appStateJS = `(() => {
  const $ = id => document.getElementById(id), d = $('app').dataset, c = $('screen'), s = c.getBoundingClientRect();
  const vis = id => !$(id).hidden && $(id).getClientRects().length > 0;
  let ink = 0;
  try { ink = c.getContext('2d').getImageData(c.width >> 1, c.height >> 1, 1, 1).data[3]; } catch (e) { ink = -1; }
  const rc = $('rfb').querySelector('canvas');
  return {state: d.state, control: d.control, kind: d.kind, url: $('url').value, title: $('url').title, msg: $('msg').textContent,
    status: $('statusText').textContent, full: document.documentElement.classList.contains('full'), height: $('app').getBoundingClientRect().height,
    screen: {x: s.left, y: s.top, w: s.width, h: s.height}, remote: {w: c.width, h: c.height}, ink,
    rfb: rc ? (r => ({w: rc.width, h: rc.height, x: r.left, y: r.top, cw: r.width, ch: r.height}))(rc.getBoundingClientRect()) : null,
    shown: {done: vis('done'), back: vis('back'), kinds: vis('kinds'), act: vis('act'), big: vis('big'), tabs: vis('tabs'), kbd: vis('kbd')},
    extAt: $('exts').hidden ? null : (r => ({x: r.left + r.width / 2, y: r.top + r.height / 2}))($('exts').firstChild.getBoundingClientRect()),
    exts: $('exts').hidden ? '' : [...$('exts').children].map(b => b.textContent).join('|'),
    tabs: document.querySelectorAll('#tabs .tab').length, theme: document.documentElement.dataset.theme || '',
    note: [...document.querySelectorAll('[role=status]')].filter(e => e.id !== 'status').map(e => e.textContent).join('|'),
    focus: document.activeElement ? document.activeElement.id : ''};
})()`

// appTestProbe is added to the app's document: it tells the host page what
// the view shows, ten times a second, and presses the view's own buttons
// when asked.
const appTestProbe = `<script>
setInterval(() => { window.parent.postMessage({__test: ` + appStateJS + `}, '*'); }, 100);
window.addEventListener('message', e => {
  const c = e.data && e.data.__do;
  if (!c) return;
  if (c.click) document.getElementById(c.click).click();
  if (c.sel) document.querySelector(c.sel).click();
  if (c.url) { const u = document.getElementById('url'); u.focus(); u.value = c.url; document.getElementById('where').requestSubmit(); }
});
</script>`

const appTestPage = `<!doctype html><title>App</title>
<button id="b" style="position:absolute;left:40px;top:40px;width:200px;height:80px"
  onclick="document.title='clicked'">Press</button>
<input id="i" style="position:absolute;left:40px;top:200px;width:300px;height:30px">
<p id="p" style="position:absolute;left:40px;top:300px">copy me</p>
<a href="/second" id="a" style="position:absolute;left:40px;top:400px">next</a>`

// appCSP is the content security policy a host makes of an app resource's
// declaration, at its strictest: the specification's default, plus what the
// resource asked for and no more.
func appCSP(meta mcp.Meta) string {
	ui, _ := meta["ui"].(map[string]any)
	csp, _ := ui["csp"].(map[string]any)
	list := func(k string) string { v, _ := csp[k].([]string); return strings.Join(v, " ") }
	res, conn := list("resourceDomains"), list("connectDomains")
	return "default-src 'none'; script-src 'self' 'unsafe-inline' " + res + "; style-src 'self' 'unsafe-inline' " + res +
		"; img-src 'self' data: " + res + "; media-src 'self' data:; font-src 'self' " + res +
		"; connect-src 'self' " + conn + "; frame-src 'none'; object-src 'none'; base-uri 'self'"
}

// appHarness is a session, the app's server pieces, a host page open in a
// second Chrome, and ways to ask that page about the views it frames.
type appHarness struct {
	t      *testing.T
	ctx    context.Context
	mgr    *manager
	cs     *mcp.ClientSession
	s      *session // the session shown
	viewer *session // the Chrome the host page is in
	shots  string
	appv   *appView
	server string      // where the server's own endpoints are: the views, and MCP at /mcp
	down   atomic.Bool // the views answer nothing while set
	// look and press are how a view is read and its buttons pressed, where
	// the host page is not this file's own.
	look  func(i int) (appState, error)
	press func(i int, cmd string) error
}

type appState struct {
	State, Control, Kind, URL, Title, Msg, Status, Note, Focus, Theme, Exts string
	Full                                                                    bool
	Height                                                                  float64
	Ink, Tabs                                                               int
	Screen                                                                  struct{ X, Y, W, H float64 }
	Remote                                                                  struct{ W, H float64 }
	RFB                                                                     *struct{ W, H, X, Y, CW, CH float64 } `json:"rfb"`
	Shown                                                                   struct{ Done, Back, Kinds, Act, Big, Tabs, Kbd bool }
}

// newAppBase is a session showing a page, and the server around it with
// the app on: the views, noVNC's modules and MCP over HTTP as runMCP mounts
// them, and a client of its own.
func newAppBase(t *testing.T, ctx context.Context, mgr *manager, mode, novnc string, tools []string) *appHarness {
	t.Helper()
	h := &appHarness{t: t, ctx: ctx, mgr: mgr, shots: os.Getenv("CHROMEMCP_TEST_SHOTS")}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/second" {
			w.Write([]byte(`<!doctype html><title>Second</title><h1>second</h1>`))
			return
		}
		w.Write([]byte(appTestPage))
	}))
	t.Cleanup(site.Close)
	s, err := mgr.start(ctx, startOptions{Device: nativeDevice, Mode: mode})
	if err != nil {
		t.Fatal(err)
	}
	h.s = s
	err = mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, s *session, tb *tab) error {
		return navigate(ctx, tb, site.URL, 20*time.Second)
	})
	if err != nil {
		t.Fatal(err)
	}

	// The server's own endpoints, as runMCP mounts them.
	if novnc == "" {
		novnc = "/nonexistent"
	}
	vh := newViewHandler(mgr, novnc)
	mux := http.NewServeMux()
	mux.HandleFunc("/view/", func(w http.ResponseWriter, r *http.Request) {
		if h.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		vh.ServeHTTP(w, r)
	})
	mux.HandleFunc(appAssets, vh.serveAppAssets)
	views := httptest.NewServer(mux)
	t.Cleanup(views.Close)
	mgr.cfg.ViewBase = views.URL
	mgr.views = newViewTokens(time.Minute)
	appv, err := newAppView(tools, views.URL)
	if err != nil {
		t.Fatal(err)
	}
	app := &mcpApp{mgr: mgr, views: vh, app: appv}
	h.cs = appTestServer(t, app)
	h.appv, h.server = appv, views.URL
	// MCP over HTTP, for a host that is a page in a browser: readable from
	// its origin, which this server leaves to whatever is in front of it.
	overHTTP, err := newHTTPHandler(newMCPServer(app, nil), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, Mcp-Protocol-Version")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		r.Header.Del("Origin")
		overHTTP.ServeHTTP(w, r)
	})
	return h
}

// newAppHarness is that, and this file's own host page open on a view of
// the session.
func newAppHarness(t *testing.T, ctx context.Context, mgr *manager, mode, novnc string, tools []string) *appHarness {
	t.Helper()
	h := newAppBase(t, ctx, mgr, mode, novnc, tools)
	h.openHost()
	return h
}

// openHost opens this file's own host page on a view of the session.
func (h *appHarness) openHost() {
	t, ctx := h.t, h.ctx
	t.Helper()
	appv, s := h.appv, h.s

	// The app's document, from an origin that is neither the host page's
	// nor the server's, under the policy its resource declares.
	read, err := h.cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: appv.uri})
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.Replace(read.Contents[0].Text, "</body>", appTestProbe+"</body>", 1)
	policy := appCSP(appv.meta)
	appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", policy)
		w.Write([]byte(doc))
	}))
	t.Cleanup(appSrv.Close)

	first := h.call("session_view", map[string]any{"session_id": s.meta.ID})
	in, _ := json.Marshal(map[string]any{"session_id": s.meta.ID})
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/call" {
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &p); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write(h.call(p.Name, p.Arguments))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, appTestHost, jsString(appSrv.URL+"/"), in, first)
	}))
	t.Cleanup(host.Close)

	h.open(host.URL)
}

// open starts the Chrome a person would be at and opens a host's page in
// it, with the clipboard theirs to use.
func (h *appHarness) open(u string) {
	h.t.Helper()
	viewer, err := h.mgr.start(h.ctx, startOptions{Device: nativeDevice})
	if err != nil {
		h.t.Fatal(err)
	}
	h.viewer = viewer
	origin := u
	if p, err := url.Parse(u); err == nil {
		origin = p.Scheme + "://" + p.Host
	}
	err = h.mgr.withTab(h.ctx, viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
		if err := navigate(ctx, tb, u, 20*time.Second); err != nil {
			return err
		}
		return chromedp.Run(tb.ctx,
			browser.SetPermission(&browser.PermissionDescriptor{Name: "clipboard-write"}, browser.PermissionSettingGranted).WithOrigin(origin),
			browser.SetPermission(&browser.PermissionDescriptor{Name: "clipboard-read"}, browser.PermissionSettingGranted).WithOrigin(origin))
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

// call calls a tool as the host would and returns its result as the host
// would hand it to a view.
func (h *appHarness) call(name string, args map[string]any) []byte {
	r, err := h.cs.CallTool(h.ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		h.t.Fatalf("%s: %v", name, err)
	}
	b, err := json.Marshal(r)
	if err != nil {
		h.t.Fatal(err)
	}
	return b
}

// host evaluates an expression in the host page.
func (h *appHarness) host(expr string, out any) {
	h.t.Helper()
	err := h.mgr.withTab(h.ctx, h.viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
		return evalJSON(ctx, tb, expr, out)
	})
	if err != nil {
		h.t.Fatalf("%s: %v", expr, err)
	}
}

// remote evaluates an expression in the session's page.
func (h *appHarness) remote(expr string, out any) {
	h.t.Helper()
	err := h.mgr.withTab(h.ctx, h.s.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
		return evalJSON(ctx, tb, expr, out)
	})
	if err != nil {
		h.t.Fatalf("%s: %v", expr, err)
	}
}

func (h *appHarness) view(i int) appState {
	var st appState
	if h.look != nil {
		st, _ = h.look(i) // a view not there yet is one in no state
		return st
	}
	h.host(fmt.Sprintf("(window.__apps[%d] || {})", i), &st)
	return st
}

// until waits for a view to be as wanted.
func (h *appHarness) until(i int, what string, ok func(appState) bool) appState {
	h.t.Helper()
	var st appState
	for n := 0; n < 150; n++ {
		if st = h.view(i); ok(st) {
			return st
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.shot("failed")
	h.t.Fatalf("view %d never %s: %+v", i, what, st)
	return st
}

func (h *appHarness) do(i int, cmd string) {
	h.t.Helper()
	if h.press != nil {
		if err := h.press(i, cmd); err != nil {
			h.t.Fatalf("%s: %v", cmd, err)
		}
		return
	}
	var ok bool
	h.host(fmt.Sprintf("(window.__do(%d, %s), true)", i, cmd), &ok)
}

// input runs actions -- a person's mouse and keys -- in the host page.
func (h *appHarness) input(actions ...chromedp.Action) {
	h.t.Helper()
	err := h.mgr.withTab(h.ctx, h.viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
		return chromedp.Run(tb.ctx, actions...)
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

// ctrl is Ctrl and a key, pressed as a person presses them; commands are
// what the browser does at it (paste), which a key sent over DevTools must
// name to have done.
func ctrl(key, code string, vk int64, commands ...string) chromedp.Action {
	return chromedp.ActionFunc(func(ctx context.Context) error {
		down := input.DispatchKeyEvent(input.KeyRawDown).WithKey(key).WithCode(code).WithWindowsVirtualKeyCode(vk).WithModifiers(input.ModifierCtrl)
		if len(commands) > 0 {
			down = down.WithCommands(commands)
		}
		for _, k := range []*input.DispatchKeyEventParams{
			input.DispatchKeyEvent(input.KeyRawDown).WithKey("Control").WithCode("ControlLeft").WithWindowsVirtualKeyCode(17).WithModifiers(input.ModifierCtrl),
			down,
			input.DispatchKeyEvent(input.KeyUp).WithKey(key).WithCode(code).WithWindowsVirtualKeyCode(vk).WithModifiers(input.ModifierCtrl),
			input.DispatchKeyEvent(input.KeyUp).WithKey("Control").WithCode("ControlLeft").WithWindowsVirtualKeyCode(17),
		} {
			if err := k.Do(ctx); err != nil {
				return err
			}
		}
		return nil
	})
}

// click clicks where a point of the remote page is drawn in a view.
func (h *appHarness) click(i int, x, y float64) {
	h.t.Helper()
	var p struct{ X, Y float64 }
	h.host(fmt.Sprintf("window.__at(%d, %v, %v)", i, x, y), &p)
	h.input(chromedp.MouseClickXY(p.X, p.Y))
}

// logged reports whether the host heard a method from a view, with params
// containing a string.
func (h *appHarness) logged(method, containing string) bool {
	var n int
	h.host(fmt.Sprintf("window.__log.filter(m => m.method === %s && JSON.stringify(m.params || {}).includes(%s)).length", jsString(method), jsString(containing)), &n)
	return n > 0
}

// shot saves a picture of the host page, where a directory for them was
// given (CHROMEMCP_TEST_SHOTS).
func (h *appHarness) shot(name string) {
	if h.shots == "" {
		return
	}
	h.mgr.withTab(h.ctx, h.viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
		return chromedp.Run(tb.ctx, chromedp.ActionFunc(func(ctx context.Context) error {
			b, err := page.CaptureScreenshot().Do(ctx)
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(h.shots, strings.ReplaceAll(h.t.Name(), "/", "-")+"-"+name+".png"), b, 0o644)
		}))
	})
}

// The app in a host: it shakes hands, takes the ticket from the tool result
// it is given, shows the session's page, and a person's hand on it reaches
// the page only once they have taken control. What they do after that --
// click, type, paste, copy, go somewhere, hand back -- arrives, and the
// host is told. A parked session is not started by looking at it.
func TestAppView(t *testing.T) {
	mgr := testChrome(t)
	mgr.cfg.MaxRunning = 3
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	h := newAppHarness(t, ctx, mgr, "", "", []string{"session_view"})

	st := h.until(0, "showed the page", func(s appState) bool { return s.State == "live" && s.Ink == 255 })
	h.shot("live")
	if st.Kind != "cast" || st.Control != "0" || st.Theme != "light" || st.Shown.Kinds || st.Shown.Back {
		t.Errorf("at first: %+v", st)
	}
	if !strings.Contains(st.URL, "127.0.0.1") {
		t.Errorf("the address shown is %q", st.URL)
	}
	// 600 wide, the page's 900x600 shape: 400 tall, plus the bar.
	if st.Screen.W != 598 || st.Screen.H < 390 || st.Screen.H > 402 || st.Height < 430 || st.Height > 450 {
		t.Errorf("laid out %vx%v in a view %v tall", st.Screen.W, st.Screen.H, st.Height)
	}
	for _, m := range []string{"ui/initialize", "ui/notifications/initialized", "ui/notifications/size-changed"} {
		if !h.logged(m, "") {
			t.Errorf("the host never heard %s", m)
		}
	}
	if !h.logged("ui/initialize", `"protocolVersion":"2026-01-26"`) || !h.logged("ui/initialize", `"availableDisplayModes":["inline","fullscreen"]`) {
		t.Error("ui/initialize did not say what the app is")
	}
	if h.logged("tools/call", "") {
		t.Error("a view with a good ticket asked for another")
	}

	// A click while watching takes control and goes no further.
	h.click(0, 140, 80)
	st = h.until(0, "took control", func(s appState) bool { return s.Control == "1" })
	var title string
	h.remote("document.title", &title)
	if title != "App" {
		t.Errorf("the click that took control reached the page: title %q", title)
	}
	if !st.Shown.Back || !st.Shown.Done || st.Focus != "stage" {
		t.Errorf("in control: %+v", st)
	}
	if !h.logged("ui/update-model-context", "has taken control of browser session "+h.s.meta.ID) {
		t.Error("the host was not told the user took control")
	}
	// Then the page hears the hand: a click, and typing.
	h.click(0, 140, 80)
	for i := 0; i < 50 && title != "clicked"; i++ {
		time.Sleep(100 * time.Millisecond)
		h.remote("document.title", &title)
	}
	if title != "clicked" {
		t.Fatalf("the click did not reach the page: title %q", title)
	}
	h.click(0, 190, 215)
	h.input(chromedp.KeyEvent("hi there"))
	var val string
	for i := 0; i < 50 && val != "hi there"; i++ {
		time.Sleep(100 * time.Millisecond)
		h.remote("document.getElementById('i').value", &val)
	}
	if val != "hi there" {
		t.Errorf("typed %q into the page, want %q", val, "hi there")
	}

	// Paste: the viewer's clipboard, typed into the field in focus.
	h.host(`navigator.clipboard.writeText(" + pasted").then(() => true)`, new(bool))
	h.input(ctrl("v", "KeyV", 86, "paste"))
	for i := 0; i < 50 && val != "hi there + pasted"; i++ {
		time.Sleep(100 * time.Millisecond)
		h.remote("document.getElementById('i').value", &val)
	}
	if val != "hi there + pasted" {
		t.Errorf("after the paste the field holds %q", val)
	}
	h.until(0, "said it pasted", func(s appState) bool { return strings.Contains(s.Note, "Pasted 9 characters") && s.Focus == "stage" })

	// Copy: what is selected in the page, onto the viewer's clipboard.
	h.remote(`(getSelection().selectAllChildren(document.getElementById('p')), true)`, new(bool))
	h.input(ctrl("c", "KeyC", 67))
	h.until(0, "said it copied", func(s appState) bool { return strings.Contains(s.Note, "Copied to your clipboard") })
	var clip string
	h.host(`navigator.clipboard.readText()`, &clip)
	if clip != "copy me" {
		t.Errorf("the viewer's clipboard holds %q, want %q", clip, "copy me")
	}

	// The address bar goes somewhere, and back comes back.
	var second string
	h.remote("location.origin + '/second'", &second)
	h.do(0, `{url: `+jsString(second)+`}`)
	h.until(0, "showed the second page", func(s appState) bool { return strings.HasSuffix(s.URL, "/second") })
	h.do(0, `{click: "back"}`)
	h.until(0, "went back", func(s appState) bool { return !strings.HasSuffix(s.URL, "/second") && s.URL != "" })

	// A second tab shows in the view, with the tabs to pick between.
	h.do(0, `{click: "big"}`)
	st = h.until(0, "went full screen", func(s appState) bool { return s.Full && s.Shown.Tabs })
	h.shot("fullscreen")
	if !h.logged("ui/request-display-mode", `"mode":"fullscreen"`) || st.Screen.W != 880 || st.Height != 560 {
		t.Errorf("full screen: %+v", st)
	}
	err := mgr.withTab(ctx, h.s.meta.ID, "", func(ctx context.Context, s *session, tb *tab) error {
		_, err := s.newTab(ctx, second)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	h.until(0, "showed the new tab", func(s appState) bool { return s.Tabs == 2 && strings.HasSuffix(s.URL, "/second") })
	// And the view opens and closes tabs of its own.
	h.do(0, `{click: "newtab"}`)
	h.until(0, "opened a tab", func(s appState) bool { return s.Tabs == 3 && s.URL == "about:blank" })
	h.do(0, `{sel: "#tabs .tab.cur .x"}`)
	h.until(0, "closed it", func(s appState) bool { return s.Tabs == 2 && s.URL != "about:blank" })
	h.do(0, `{click: "big"}`)
	h.until(0, "came back to the conversation", func(s appState) bool { return !s.Full })

	// Done: control is let go, and the conversation hears of it.
	h.do(0, `{click: "done"}`)
	h.until(0, "released control", func(s appState) bool { return s.Control == "0" })
	for i := 0; i < 30 && !h.logged("ui/message", "finished in the browser (session "+h.s.meta.ID+")"); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if !h.logged("ui/message", "finished in the browser (session "+h.s.meta.ID+")") || !h.logged("ui/message", `"role":"user"`) {
		t.Error("Done sent the conversation no message")
	}
	h.do(0, `{click: "pop"}`)
	for i := 0; i < 30 && !h.logged("ui/open-link", "/view/"); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if !h.logged("ui/open-link", "/view/") {
		t.Error("the link was not opened through the host")
	}

	// A newer view of the same session takes over from this one.
	var ok bool
	h.host(fmt.Sprintf("(window.__add(%s), true)", h.call("session_view", map[string]any{"session_id": h.s.meta.ID})), &ok)
	h.until(1, "showed the page", func(s appState) bool { return s.State == "live" && s.Ink == 255 })
	st = h.until(0, "gave way to the newer view", func(s appState) bool { return s.State == "superseded" })
	h.shot("superseded")
	if !st.Shown.Act {
		t.Errorf("the older view offers no way back: %+v", st)
	}
	h.do(0, `{click: "act"}`)
	h.until(0, "took the session back", func(s appState) bool { return s.State == "live" })
	h.until(1, "gave way in turn", func(s appState) bool { return s.State == "superseded" })

	// Parked: the view says so, asks for nothing to be started, and starts
	// it when asked to.
	h.call("session_stop", map[string]any{"session_id": h.s.meta.ID})
	st = h.until(0, "said the session is parked", func(s appState) bool { return s.State == "parked" })
	h.shot("parked")
	if h.s.isRunningQuick() || !st.Shown.Act {
		t.Errorf("parked: running %v, %+v", h.s.isRunningQuick(), st)
	}
	if !h.logged("tools/call", `"name":"view_ticket"`) || h.logged("tools/call", `"resume":true`) {
		t.Error("the view should have asked for a ticket, and not for a resume")
	}
	if n := h.s.viewers.Load(); n != 0 {
		t.Errorf("%d views still count as watching a parked session", n)
	}
	h.do(0, `{click: "act"}`)
	h.until(0, "showed the resumed session", func(s appState) bool { return s.State == "live" })
	if !h.logged("tools/call", `"resume":true`) || !h.s.isRunningQuick() {
		t.Error("the session was not resumed through the host")
	}

	// Gone: the view ends.
	h.call("session_delete", map[string]any{"session_id": h.s.meta.ID})
	st = h.until(0, "said the session has ended", func(s appState) bool { return s.State == "ended" })
	if st.Shown.Act {
		t.Errorf("a view of a deleted session offers to do something: %+v", st)
	}
}

// A view whose host passes on only the words of the tool result -- no
// _meta -- still finds its session, and its ticket in the link.
func TestAppViewFromText(t *testing.T) {
	mgr := testChrome(t)
	mgr.cfg.MaxRunning = 3
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	h := newAppHarness(t, ctx, mgr, "", "", []string{"session_view"})
	h.until(0, "showed the page", func(s appState) bool { return s.State == "live" && s.Ink == 255 })
	var res map[string]any
	if err := json.Unmarshal(h.call("session_view", map[string]any{"session_id": h.s.meta.ID}), &res); err != nil {
		t.Fatal(err)
	}
	if res["_meta"] == nil {
		t.Fatal("session_view's result carries no ticket")
	}
	if res["structuredContent"] != nil {
		t.Error("session_view's result has structured content, which some clients show a model in place of its words")
	}
	// A second later, so that the two results' times differ in their words,
	// which give them to the second.
	time.Sleep(1100 * time.Millisecond)
	if err := json.Unmarshal(h.call("session_view", map[string]any{"session_id": h.s.meta.ID}), &res); err != nil {
		t.Fatal(err)
	}
	delete(res, "_meta")
	bare, _ := json.Marshal(res)
	var ok bool
	h.host(fmt.Sprintf("(window.__add(%s), true)", bare), &ok)
	h.until(1, "showed the page from the link in the words", func(s appState) bool { return s.State == "live" && s.Ink == 255 })
	h.until(0, "gave way to it", func(s appState) bool { return s.State == "superseded" })
	if h.logged("tools/call", "") {
		t.Error("a view with a good link in its result's words asked for a ticket")
	}

	// A server that cannot be reached is tried a few times and then left
	// alone, until the person asks again: not for ever, with a tool call
	// each time.
	h.down.Store(true)
	h.do(0, `{click: "act"}`) // "Show it here"
	began := time.Now()
	st := h.until(0, "gave up on a server that is not there", func(s appState) bool { return s.State == "error" })
	if took := time.Since(began); took < 5*time.Second || !st.Shown.Act || !strings.Contains(st.Msg, "lost its connection") {
		t.Errorf("gave up after %s: %+v", took.Round(time.Millisecond), st)
	}
	asked := func() (n int) {
		h.host(`window.__log.filter(m => m.method === 'tools/call').length`, &n)
		return n
	}
	n := asked()
	if n < 1 || n > 4 {
		t.Errorf("asked for a ticket %d times while the server was away, want a few", n)
	}
	time.Sleep(1500 * time.Millisecond)
	if again := asked(); again != n || h.view(0).State != "error" {
		t.Errorf("went on trying after it gave up: %d calls, then %d", n, again)
	}
	h.down.Store(false)
	h.do(0, `{click: "act"}`) // "Reconnect"
	h.until(0, "came back when asked", func(s appState) bool { return s.State == "live" && s.Ink == 255 })
}

// The whole display, where the session has one: noVNC's client, imported
// from the server into the app's own origin, under the app's policy.
func TestAppViewRFB(t *testing.T) {
	novnc := os.Getenv("CHROMEMCP_TEST_NOVNC")
	if defaultXvnc() == "" || novnc == "" {
		t.Skip("needs Xvnc (CHROMEMCP_XVNC) and noVNC (CHROMEMCP_TEST_NOVNC)")
	}
	mgr := testChrome(t)
	mgr.cfg.Xvnc = defaultXvnc()
	mgr.cfg.MaxRunning = 3
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	h := newAppHarness(t, ctx, mgr, modeHeadful, novnc, []string{"session_view"})
	st := h.until(0, "showed the display", func(s appState) bool { return s.State == "live" && s.RFB != nil && s.RFB.W > 0 })
	h.shot("rfb")
	if st.Kind != "rfb" || !st.Shown.Kinds || st.Control != "0" {
		t.Errorf("at first: %+v", st)
	}
	// Watching, the display hears nothing; in control it does. Chrome's
	// window has its own top: find the button by where the page says it is.
	var at struct{ X, Y float64 }
	h.remote(`(() => { const r = document.getElementById('b').getBoundingClientRect();
		return {X: window.screenX + (window.outerWidth - window.innerWidth) / 2 + r.left + r.width / 2,
		        Y: window.screenY + (window.outerHeight - window.innerHeight) + r.top + r.height / 2}; })()`, &at)
	click := func() {
		var p struct{ X, Y float64 }
		h.host(fmt.Sprintf(`(() => { const f = document.querySelector('iframe').getBoundingClientRect(), c = window.__apps[0].rfb;
			return {X: f.left + c.x + %v * c.cw / c.w, Y: f.top + c.y + %v * c.ch / c.h}; })()`, at.X, at.Y), &p)
		h.input(chromedp.MouseClickXY(p.X, p.Y))
	}
	click()
	h.until(0, "took control", func(s appState) bool { return s.Control == "1" })
	var title string
	h.remote("document.title", &title)
	if title != "App" {
		t.Errorf("the click that took control reached the display: title %q", title)
	}
	click()
	for i := 0; i < 50 && title != "clicked"; i++ {
		time.Sleep(100 * time.Millisecond)
		h.remote("document.title", &title)
	}
	if title != "clicked" {
		t.Errorf("the click did not reach the display: title %q", title)
	}
	// A paste there goes by a request to the server from the app's origin,
	// which the server must let a browser make: into the field clicked.
	h.remote(`(() => { const r = document.getElementById('i').getBoundingClientRect();
		return {X: window.screenX + (window.outerWidth - window.innerWidth) / 2 + r.left + r.width / 2,
		        Y: window.screenY + (window.outerHeight - window.innerHeight) + r.top + r.height / 2}; })()`, &at)
	click()
	h.host(`navigator.clipboard.writeText("over the wire").then(() => true)`, new(bool))
	h.input(ctrl("v", "KeyV", 86, "paste"))
	var val string
	for i := 0; i < 50 && val != "over the wire"; i++ {
		time.Sleep(100 * time.Millisecond)
		h.remote("document.getElementById('i').value", &val)
	}
	if val != "over the wire" {
		t.Errorf("after a paste into the display the field holds %q", val)
	}
	h.until(0, "said it pasted", func(s appState) bool { return strings.Contains(s.Note, "Pasted 13 characters") })

	// A copy there is the remote Chrome's own, and what it put on the
	// display's clipboard comes to the viewer's.
	h.host(`navigator.clipboard.writeText("something else").then(() => true)`, new(bool))
	h.remote(`(document.getElementById('i').select(), true)`, new(bool))
	h.input(ctrl("c", "KeyC", 67))
	var clip string
	for i := 0; i < 50 && clip != "over the wire"; i++ {
		time.Sleep(100 * time.Millisecond)
		h.host(`navigator.clipboard.readText()`, &clip)
	}
	if clip != "over the wire" {
		t.Errorf("after a copy on the display the viewer's clipboard holds %q", clip)
	}

	// The page alone, by choice, and back.
	h.do(0, `{click: "kCast"}`)
	h.until(0, "showed the page alone", func(s appState) bool { return s.State == "live" && s.Kind == "cast" && s.Ink == 255 })
	h.shot("cast")
	h.do(0, `{click: "kRfb"}`)
	h.until(0, "showed the display again", func(s appState) bool { return s.State == "live" && s.Kind == "rfb" })
}

// refHost is the reference host: examples/basic-host of
// modelcontextprotocol/ext-apps, which is the SDK's own AppBridge behind a
// page that calls a tool and frames its app the way the specification asks
// -- a sandbox page of another origin, under a content security policy made
// from the resource's declaration, with the app's document written into a
// frame inside it. Nothing of the app is changed for it: a view is read by
// looking into its frame.
type refHost struct {
	*appHarness
	sandbox string
	mu      sync.Mutex
	said    []string // the page's console, and what Chrome logged about it
}

// frames are the views' frames, in the page's order: each the frame inside
// a sandbox's.
func (r *refHost) frames(ctx context.Context) ([]cdp.FrameID, error) {
	tree, err := page.GetFrameTree().Do(ctx)
	if err != nil {
		return nil, err
	}
	var ids []cdp.FrameID
	var walk func(n *page.FrameTree, parent string)
	walk = func(n *page.FrameTree, parent string) {
		if strings.HasPrefix(parent, r.sandbox) {
			ids = append(ids, n.Frame.ID)
		}
		for _, c := range n.ChildFrames {
			walk(c, n.Frame.URL)
		}
	}
	walk(tree, "")
	return ids, nil
}

// in evaluates an expression in a view's frame, in a world of its own
// beside the app's script, and gives back the value, or the object.
func (r *refHost) in(i int, expr string, out any, object *runtime.RemoteObjectID, then func(ctx context.Context) error) error {
	return r.mgr.withTab(r.ctx, r.viewer.meta.ID, "", func(_ context.Context, _ *session, tb *tab) error {
		return chromedp.Run(tb.ctx, chromedp.ActionFunc(func(ctx context.Context) error {
			ids, err := r.frames(ctx)
			if err != nil {
				return err
			}
			if i >= len(ids) {
				return fmt.Errorf("the page has %d views, wanted number %d", len(ids), i)
			}
			world, err := page.CreateIsolatedWorld(ids[i]).WithWorldName("chromemcp-test").Do(ctx)
			if err != nil {
				return err
			}
			res, exc, err := runtime.Evaluate(expr).WithContextID(world).WithReturnByValue(object == nil).WithAwaitPromise(true).Do(ctx)
			if err != nil {
				return err
			}
			if exc != nil {
				return fmt.Errorf("%s", exc.Error())
			}
			if object != nil {
				*object = res.ObjectID
			} else if out != nil && len(res.Value) > 0 {
				if err := json.Unmarshal(res.Value, out); err != nil {
					return err
				}
			}
			if then != nil {
				return then(ctx)
			}
			return nil
		}))
	})
}

// box is where an element of a view is, in the host page.
func (r *refHost) box(i int, id string) (x, y, w, h float64) {
	r.t.Helper()
	var obj runtime.RemoteObjectID
	err := r.in(i, "document.getElementById("+jsString(id)+")", nil, &obj, func(ctx context.Context) error {
		quads, err := dom.GetContentQuads().WithObjectID(obj).Do(ctx)
		if err != nil {
			return err
		}
		if len(quads) == 0 || len(quads[0]) != 8 {
			return fmt.Errorf("#%s has no box", id)
		}
		q := quads[0]
		x, y, w, h = q[0], q[1], q[2]-q[0], q[7]-q[1]
		return nil
	})
	if err != nil {
		r.t.Fatalf("#%s: %v", id, err)
	}
	return
}

// clickOn clicks the middle of an element of a view, with the mouse.
func (r *refHost) clickOn(i int, id string) {
	r.t.Helper()
	x, y, w, h := r.box(i, id)
	r.input(chromedp.MouseClickXY(x+w/2, y+h/2))
}

// clickAt clicks where a point of the remote page is drawn in a view.
func (r *refHost) clickAt(i int, px, py float64) {
	r.t.Helper()
	st := r.view(i)
	x, y, w, h := r.box(i, "screen")
	k := min(w/st.Remote.W, h/st.Remote.H)
	r.input(chromedp.MouseClickXY(x+(w-st.Remote.W*k)/2+px*k, y+(h-st.Remote.H*k)/2+py*k))
}

// heard reports whether the page's console has a line with all of these in.
func (r *refHost) heard(parts ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
line:
	for _, l := range r.said {
		for _, p := range parts {
			if !strings.Contains(l, p) {
				continue line
			}
		}
		return true
	}
	return false
}

func (r *refHost) waitHeard(what string, parts ...string) {
	r.t.Helper()
	for i := 0; i < 100; i++ {
		if r.heard(parts...) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	r.shot("failed")
	r.t.Fatalf("the reference host never %s (no console line with %q)", what, parts)
}

// call has the host page call a tool, as a person at it would: the tool
// chosen, its input typed, the button pressed.
func (r *refHost) call(tool string, in map[string]any) {
	r.t.Helper()
	raw, _ := json.Marshal(in)
	var ok bool
	r.host(fmt.Sprintf(`(() => {
		const set = (el, proto, v, ev) => { Object.getOwnPropertyDescriptor(proto, 'value').set.call(el, v); el.dispatchEvent(new Event(ev, {bubbles: true})); };
		const sel = [...document.querySelectorAll('select')].find(s => [...s.options].some(o => o.value === %s));
		if (!sel) return false;
		set(sel, HTMLSelectElement.prototype, %s, 'change');
		return true;
	})()`, jsString(tool), jsString(tool)), &ok)
	if !ok {
		r.t.Fatalf("the reference host does not offer %s", tool)
	}
	time.Sleep(200 * time.Millisecond)
	r.host(fmt.Sprintf(`(() => {
		const ta = document.querySelector('textarea');
		Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(ta, %s);
		ta.dispatchEvent(new Event('input', {bubbles: true}));
		return true;
	})()`, jsString(string(raw))), &ok)
	time.Sleep(200 * time.Millisecond)
	r.host(`(document.querySelector('button[type=submit]').click(), true)`, &ok)
}

// newRefHost starts the reference host's own server (serve.ts, by node)
// against this test's server, and opens its page.
func newRefHost(t *testing.T, h *appHarness, dir string) *refHost {
	t.Helper()
	node, err := exec.LookPath("node")
	if dir == "" || err != nil {
		t.Skip("needs a built examples/basic-host of modelcontextprotocol/ext-apps (CHROMEMCP_TEST_BASIC_HOST) and node")
	}
	// The sandbox's address is built into the host's page.
	const sandbox = "http://localhost:8081/"
	if c, err := net.DialTimeout("tcp", "127.0.0.1:8081", time.Second); err == nil {
		c.Close()
		t.Skip("port 8081, where the reference host's page expects its sandbox, is taken")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	servers, _ := json.Marshal([]string{h.server + "/mcp"})
	cmd := exec.Command(node, "serve.ts")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), fmt.Sprintf("HOST_PORT=%d", port), "SANDBOX_PORT=8081", "SERVERS="+string(servers))
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	hostURL := fmt.Sprintf("http://localhost:%d", port)
	for i := 0; ; i++ {
		res, err := http.Get(hostURL + "/api/servers")
		if err == nil {
			res.Body.Close()
			if _, err := http.Get(sandbox + "sandbox.html"); err == nil {
				break
			}
		}
		if i > 100 {
			t.Fatalf("the reference host's server did not come up: %v\n%s", err, out.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	r := &refHost{appHarness: h, sandbox: sandbox}
	h.look = func(i int) (appState, error) {
		var st appState
		err := r.in(i, appStateJS, &st, nil, nil)
		return st, err
	}
	h.press = func(i int, cmd string) error {
		return r.in(i, `(c => {
			if (c.click) document.getElementById(c.click).click();
			if (c.sel) document.querySelector(c.sel).click();
			if (c.url) { const u = document.getElementById('url'); u.focus(); u.value = c.url; document.getElementById('where').requestSubmit(); }
			return true;
		})(`+cmd+`)`, nil, nil, nil)
	}
	h.open(hostURL + "/index.html?tool=session_view")
	err = h.mgr.withTab(h.ctx, h.viewer.meta.ID, "", func(_ context.Context, _ *session, tb *tab) error {
		chromedp.ListenTarget(tb.ctx, func(ev any) {
			var line string
			switch e := ev.(type) {
			case *runtime.EventConsoleAPICalled:
				for _, a := range e.Args {
					if len(a.Value) > 0 {
						line += string(a.Value) + " "
					} else {
						line += a.Description + " "
					}
				}
			case *cdplog.EventEntryAdded:
				line = "[" + string(e.Entry.Source) + " " + string(e.Entry.Level) + "] " + e.Entry.Text + " " + e.Entry.URL
			case *runtime.EventExceptionThrown:
				line = "[exception] " + e.ExceptionDetails.Error()
			}
			if line != "" {
				r.mu.Lock()
				r.said = append(r.said, line)
				r.mu.Unlock()
			}
		})
		return chromedp.Run(tb.ctx, cdplog.Enable(), chromedp.Reload())
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, l := range r.said {
			if len(l) > 600 {
				l = l[:600] + "…"
			}
			t.Log("host page: " + l)
		}
	})
	// The page has connected when it offers the server's tools.
	var tools []string
	for i := 0; i < 100 && len(tools) == 0; i++ {
		time.Sleep(100 * time.Millisecond)
		h.host(`[...document.querySelectorAll('select')].flatMap(s => [...s.options].map(o => o.value)).filter(v => v.includes('_'))`, &tools)
	}
	if len(tools) == 0 {
		h.shot("failed")
		t.Fatalf("the reference host did not connect to the server\n%s", out.String())
	}
	joined := " " + strings.Join(tools, " ") + " "
	if !strings.Contains(joined, " session_view ") || strings.Contains(joined, " view_ticket ") {
		t.Errorf("the reference host offers a person %v: session_view should be there, and view_ticket, which is the app's alone, should not", tools)
	}
	return r
}

// The app in the reference host, unchanged, to check this file's own idea
// of a host against the SDK's: the declarations are found and accepted, the
// document runs under the policy made from them, the handshake and every
// message the view sends pass the bridge's validation, and what the bridge
// sends -- its context, the tool's result, a teardown -- is understood.
func TestAppReferenceHost(t *testing.T) {
	dir := os.Getenv("CHROMEMCP_TEST_BASIC_HOST")
	if dir == "" {
		t.Skip("needs a built examples/basic-host of modelcontextprotocol/ext-apps (CHROMEMCP_TEST_BASIC_HOST)")
	}
	novnc, mode := os.Getenv("CHROMEMCP_TEST_NOVNC"), ""
	mgr := testChrome(t)
	mgr.cfg.MaxRunning = 3
	if defaultXvnc() != "" && novnc != "" {
		mgr.cfg.Xvnc, mode = defaultXvnc(), modeHeadful // the whole display too, then
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	h := newAppBase(t, ctx, mgr, mode, novnc, []string{"session_view"})
	r := newRefHost(t, h, dir)
	id := h.s.meta.ID

	r.call("session_view", map[string]any{"session_id": id})
	st := h.until(0, "showed the session", func(s appState) bool {
		return s.State == "live" && (s.Ink == 255 || s.RFB != nil && s.RFB.W > 0)
	})
	h.shot("live")
	r.waitHeard("read the app's resource", "Reading UI resource:", h.appv.uri)
	r.waitHeard("made a policy of the resource's declaration", "Loading sandbox proxy", "connectDomains", h.server)
	r.waitHeard("heard the view finish its handshake", "MCP App initialized")
	if r.heard("Content Security Policy") || r.heard("[exception]") {
		t.Error("the page's console has a refusal or an exception in it")
	}
	if mode == modeHeadful {
		// The whole display came by noVNC's modules, imported under the
		// reference policy; the page alone is a press away.
		if st.Kind != "rfb" || !st.Shown.Kinds {
			t.Errorf("a session with a display: %+v", st)
		}
		h.do(0, `{click: "kCast"}`)
		st = h.until(0, "showed the page alone", func(s appState) bool { return s.State == "live" && s.Kind == "cast" && s.Ink == 255 })
	}
	if st.Control != "0" || st.Theme == "" || st.Shown.Done {
		// Done sends the conversation a message, which this host does not
		// say it takes.
		t.Errorf("at first: %+v", st)
	}
	// The host made its frame as tall as the view said it is.
	var frameH float64
	h.host(`document.querySelector('iframe').clientHeight`, &frameH)
	for i := 0; i < 30 && (frameH < st.Height-2 || frameH > st.Height+2); i++ {
		time.Sleep(100 * time.Millisecond)
		st = h.view(0)
		h.host(`document.querySelector('iframe').clientHeight`, &frameH)
	}
	if frameH < st.Height-2 || frameH > st.Height+2 || st.Height < 200 {
		t.Errorf("the view is %v tall in a frame %v tall", st.Height, frameH)
	}

	// Control, by a click; the model's context is told; the page hears the
	// next click.
	r.clickAt(0, 140, 80)
	h.until(0, "took control", func(s appState) bool { return s.Control == "1" })
	r.waitHeard("took the model's context", "Model context update from MCP App")
	// The host shows what it was told.
	var told bool
	for i := 0; i < 50 && !told; i++ {
		time.Sleep(100 * time.Millisecond)
		h.host(`document.body.innerText.includes(`+jsString("has taken control of browser session "+id)+`)`, &told)
	}
	if !told {
		t.Error("the host does not show the model's context saying the user took control")
	}
	r.clickAt(0, 140, 80)
	var title string
	for i := 0; i < 50 && title != "clicked"; i++ {
		time.Sleep(100 * time.Millisecond)
		h.remote("document.title", &title)
	}
	if title != "clicked" {
		t.Errorf("the click did not reach the page: title %q", title)
	}

	// Full screen and back, as the host grants them.
	r.clickOn(0, "big")
	h.until(0, "went full screen", func(s appState) bool { return s.Full })
	r.waitHeard("was asked for full screen", "Display mode request from MCP App")
	h.shot("fullscreen")
	r.clickOn(0, "big")
	h.until(0, "came back", func(s appState) bool { return !s.Full })
	// A link, through the host.
	r.clickOn(0, "pop")
	r.waitHeard("was asked to open the link", "Open link request")

	// The app's own tool, through the host: a parked session is seen to be
	// parked, and started again when asked.
	h.call("session_stop", map[string]any{"session_id": id})
	h.until(0, "said the session is parked", func(s appState) bool { return s.State == "parked" })
	if h.s.isRunningQuick() {
		t.Error("the view started a parked session by looking at it")
	}
	r.clickOn(0, "act")
	h.until(0, "showed the resumed session", func(s appState) bool { return s.State == "live" })
	if !h.s.isRunningQuick() {
		t.Error("the session was not resumed through the host")
	}

	// A second view takes over from the first; closing a view lets go of
	// the session.
	r.call("session_view", map[string]any{"session_id": id})
	h.until(1, "showed the session", func(s appState) bool { return s.State == "live" })
	h.until(0, "gave way to the newer view", func(s appState) bool { return s.State == "superseded" })
	h.shot("two")
	var closed int
	h.host(`(() => { const b = [...document.querySelectorAll('button')].filter(b => /close/i.test(b.className + b.title + b.getAttribute('aria-label'))); b.forEach(x => x.click()); return b.length; })()`, &closed)
	if closed != 2 {
		t.Fatalf("found %d close buttons on the host's page, want 2", closed)
	}
	r.waitHeard("asked the view to tear down", "Sending teardown notification to MCP App")
	for i := 0; i < 50 && h.s.viewers.Load() != 0; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if n := h.s.viewers.Load(); n != 0 {
		t.Errorf("%d connections still watch the session after its views were closed", n)
	}
	if r.heard("Teardown request failed") {
		t.Error("the view did not answer the teardown")
	}
	if r.heard("Content Security Policy") || r.heard("[exception]") {
		t.Error("the page's console has a refusal or an exception in it")
	}
}

// The paste endpoint takes a view's request from another origin -- the
// app's, in its host's frame -- when it says it is a view's, and no other.
func TestPasteAcrossOrigins(t *testing.T) {
	novnc := t.TempDir()
	os.WriteFile(filepath.Join(novnc, "vnc.html"), []byte("<html><body>noVNC</body></html>"), 0o600)
	mgr := &manager{cfg: &managerConfig{Xvnc: "/usr/bin/Xvnc"}, views: newViewTokens(time.Minute), sessions: map[string]*session{}}
	h := newViewHandler(mgr, novnc)
	tok, _ := mgr.views.issue("s-1")
	do := func(method string, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/view/"+tok+"/paste", strings.NewReader("secret"))
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const origin = "https://0123abcd.claudemcpcontent.com"
	// The preflight a browser sends first, for the header.
	w := do("OPTIONS", map[string]string{"Origin": origin, "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "content-type,x-chromemcp-view"})
	if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "*" ||
		!strings.Contains(strings.ToLower(w.Header().Get("Access-Control-Allow-Headers")), "x-chromemcp-view") ||
		!strings.Contains(w.Header().Get("Access-Control-Allow-Methods"), "POST") {
		t.Errorf("preflight: %d %v", w.Code, w.Header())
	}
	// Then the paste: as far as the session, which this test has none of.
	w = do("POST", map[string]string{"Origin": origin, "Sec-Fetch-Site": "cross-site", pasteAppHeader: "app"})
	if w.Code != http.StatusNotFound || w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("a view's paste from another origin: %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	// Without the header -- which a page cannot send across origins unless
	// the preflight allowed it, and a form cannot send at all -- it is not
	// a view's.
	w = do("POST", map[string]string{"Origin": "https://elsewhere.example", "Sec-Fetch-Site": "cross-site"})
	if w.Code != http.StatusForbidden {
		t.Errorf("a paste from another origin that is no view's: %d", w.Code)
	}
	// And a bad token opens nothing, whatever it says.
	r := httptest.NewRequest("POST", "/view/nope/paste", strings.NewReader("secret"))
	r.Header.Set(pasteAppHeader, "app")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("a bad token got %d", w.Code)
	}
}

// What the screencast's connection takes for the view as an app, which has
// no browser window around the page: an address bar and its buttons, tabs
// opened and closed, text from a keyboard with no keys, the selection for
// the viewer's clipboard. And a view of a browser that has closed is told.
func TestCastViewControls(t *testing.T) {
	mgr := testChrome(t)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/second" {
			w.Write([]byte(`<!doctype html><title>Second</title><h1>second</h1>`))
			return
		}
		w.Write([]byte(appTestPage))
	}))
	defer site.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := mgr.start(ctx, startOptions{Device: nativeDevice})
	if err != nil {
		t.Fatal(err)
	}
	page := func(expr string, out any) {
		t.Helper()
		err := mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, s *session, tb *tab) error { return evalJSON(ctx, tb, expr, out) })
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
	}
	err = mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, s *session, tb *tab) error {
		return navigate(ctx, tb, site.URL, 20*time.Second)
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.views = newViewTokens(time.Minute)
	views := httptest.NewServer(newViewHandler(mgr, "/nonexistent"))
	defer views.Close()
	tok, _ := mgr.views.issue(s.meta.ID)
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(views.URL, "http")+"/view/"+tok+"/cast.ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.SetReadLimit(16 << 20)

	type msg struct {
		T, Text, Msg string
		Tabs         []castTab
	}
	got, closed := make(chan msg, 256), make(chan error, 1)
	go func() {
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				closed <- err
				return
			}
			var m msg
			if json.Unmarshal(data, &m); m.T != "frame" {
				got <- m
			}
		}
	}()
	// until reads the view's messages up to one that is what is wanted.
	until := func(what string, ok func(m msg) bool) msg {
		t.Helper()
		deadline := time.After(15 * time.Second)
		for {
			select {
			case m := <-got:
				if ok(m) {
					return m
				}
			case err := <-closed:
				t.Fatalf("the view closed before it %s: %v", what, err)
			case <-deadline:
				t.Fatalf("the view never %s", what)
			}
		}
	}
	current := func(m msg) castTab {
		for _, tb := range m.Tabs {
			if tb.Current {
				return tb
			}
		}
		return castTab{}
	}
	at := func(what string, n int, suffix string) msg {
		t.Helper()
		return until(what, func(m msg) bool {
			return m.T == "tabs" && len(m.Tabs) == n && strings.HasSuffix(current(m).URL, suffix)
		})
	}
	send := func(m castIn) {
		t.Helper()
		b, _ := json.Marshal(m)
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	root := strings.TrimPrefix(site.URL, "http://") + "/"
	at("showed the page", 1, root)

	// The address bar and its buttons.
	send(castIn{T: "nav", Action: "goto", URL: site.URL + "/second"})
	at("went to the address", 1, "/second")
	send(castIn{T: "nav", Action: "back"})
	at("went back", 1, root)
	send(castIn{T: "nav", Action: "forward"})
	at("went forward", 1, "/second")
	send(castIn{T: "nav", Action: "back"})
	at("went back again", 1, root)
	send(castIn{T: "nav", Action: "goto", URL: "http://[::1"})
	until("refused what is no address", func(m msg) bool { return m.T == "note" && strings.Contains(m.Msg, "Not an address") })
	page("(window.marked = true)", new(bool))
	send(castIn{T: "nav", Action: "reload"})
	for i, marked := 0, true; marked; i++ {
		if i > 50 {
			t.Fatal("reload did not load the page again")
		}
		time.Sleep(100 * time.Millisecond)
		page("(window.marked === true)", &marked)
	}

	// Text as a phone's keyboard commits it, into the field clicked.
	send(castIn{T: "mouse", Type: "mousePressed", X: 190, Y: 215, Button: "left", Buttons: 1, ClickCount: 1})
	send(castIn{T: "mouse", Type: "mouseReleased", X: 190, Y: 215, Button: "left", ClickCount: 1})
	send(castIn{T: "text", Text: "héllo, 世界"})
	var val string
	for i := 0; i < 50 && val != "héllo, 世界"; i++ {
		time.Sleep(100 * time.Millisecond)
		page("document.getElementById('i').value", &val)
	}
	if val != "héllo, 世界" {
		t.Errorf("text sent whole arrived as %q", val)
	}

	// The selection, for the viewer's clipboard: a field's, the page's,
	// and never a password's.
	copied := func() string {
		t.Helper()
		send(castIn{T: "copy"})
		return until("answered a copy", func(m msg) bool { return m.T == "copy" }).Text
	}
	page("(document.getElementById('i').setSelectionRange(0, 5), true)", new(bool))
	if got := copied(); got != "héllo" {
		t.Errorf("copied %q from the field, want %q", got, "héllo")
	}
	page("(document.activeElement.blur(), getSelection().selectAllChildren(document.getElementById('p')), true)", new(bool))
	if got := copied(); got != "copy me" {
		t.Errorf("copied %q from the page, want %q", got, "copy me")
	}
	page("(() => { const i = document.getElementById('i'); i.type = 'password'; i.focus(); i.select(); getSelection().removeAllRanges(); return true })()", new(bool))
	if got := copied(); got != "" {
		t.Errorf("copied %q from a password field", got)
	}

	// Tabs: one opened is shown, and closed again; the last one stays.
	send(castIn{T: "newtab"})
	blank := current(at("showed a new tab", 2, "about:blank"))
	send(castIn{T: "closetab", ID: blank.ID})
	last := current(at("closed it and showed the first again", 1, root))
	send(castIn{T: "closetab", ID: last.ID})
	send(castIn{T: "nav", Action: "goto", URL: site.URL + "/second"})
	at("kept its last tab", 1, "/second")

	// The browser closes: the view is told, and no longer counts as
	// someone watching.
	s.mu.Lock()
	s.park()
	s.mu.Unlock()
	select {
	case err := <-closed:
		if websocket.CloseStatus(err) != websocket.StatusGoingAway || !strings.Contains(err.Error(), "browser closed") {
			t.Errorf("the view of a closed browser ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the view of a closed browser stayed open")
	}
	for i := 0; i < 50 && s.viewers.Load() != 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if n := s.viewers.Load(); n != 0 {
		t.Errorf("viewers = %d after the browser closed", n)
	}
}
