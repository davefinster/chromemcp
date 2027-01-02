package main

// The live views' extension buttons (extensions.go, castview.go), with a
// stand-in for a password manager: an extension with a popup and a worker,
// loaded into a running session over DevTools, which is also how one that
// Chrome installs late arrives.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// loadStandIn puts the stand-in, "Vault", into a running session and returns
// its id. Its popup says which page it is for, and fills that page's field
// when its button is pressed, which Chrome allows it only for a page it was
// opened on from the toolbar.
func loadStandIn(t *testing.T, ctx context.Context, cc *cdpConn) string {
	t.Helper()
	dir, _ := standIn(t)
	var res struct {
		ID string `json:"id"`
	}
	if err := cc.call(ctx, "", "Extensions.loadUnpacked", map[string]any{"path": dir}, &res); err != nil {
		t.Skipf("this Chrome loads no extension over DevTools: %v", err)
	}
	return res.ID
}

// standIn writes the stand-in to a directory and returns that and the id it
// will have, which Chrome makes from the directory's name. Its script marks
// every page it runs in.
func standIn(t *testing.T) (dir, id string) {
	t.Helper()
	dir = t.TempDir()
	for name, body := range map[string]string{
		"manifest.json": `{"manifest_version": 3, "name": "Stand-in Vault", "short_name": "Vault", "version": "1.0", "permissions": ["activeTab", "scripting"],
			"content_scripts": [{"matches": ["<all_urls>"], "js": ["page.js"]}],
			"action": {"default_popup": "popup/index.html"}, "background": {"service_worker": "bg.js"}}`,
		"page.js":          `document.documentElement.dataset.vault = "here";`,
		"bg.js":            `self.addEventListener("install", () => {});`,
		"popup/index.html": `<!doctype html><title>Vault popup</title><body style="background:#246;color:#fff;font:20px sans-serif"><h2>Vault is locked</h2><input id="pw" type="password" autofocus><button id="fill">Fill</button><p id="page"></p><script src="popup.js"></script>`,
		"popup/popup.js": `const tab = chrome.tabs.query({active: true, currentWindow: true}).then(t => t[0]);
			tab.then(t => { document.getElementById('page').textContent = t.url || 'unknown'; });
			document.getElementById('fill').onclick = async () => {
				await chrome.scripting.executeScript({target: {tabId: (await tab).id}, func: () => { document.querySelector('input').value = 'filled'; }});
				window.close();
			};`,
	} {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range sha256.Sum256([]byte(dir)) {
		id += string([]byte{'a' + b>>4, 'a' + b&15})
	}
	return dir, id[:32]
}

// sessionCDP is a DevTools connection of the test's own to a session.
func sessionCDP(t *testing.T, ctx context.Context, s *session) *cdpConn {
	t.Helper()
	cc, err := dialCDP(ctx, *s.cdpURL.Load(), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cc.close)
	go cc.events(func(*cdproto.Message) {})
	return cc
}

// pagesAt are the browser's pages whose address contains sub.
func pagesAt(t *testing.T, ctx context.Context, cc *cdpConn, sub string) (out []*target.Info) {
	t.Helper()
	var res target.GetTargetsReturns
	if err := cc.call(ctx, "", "Target.getTargets", nil, &res); err != nil {
		t.Fatal(err)
	}
	for _, info := range res.TargetInfos {
		if info.Type == "page" && strings.Contains(info.URL, sub) {
			out = append(out, info)
		}
	}
	return out
}

// pageEval evaluates an expression in a page, as with a person's click.
func pageEval(t *testing.T, ctx context.Context, cc *cdpConn, id target.ID, expr string) string {
	t.Helper()
	var att struct {
		SessionID target.SessionID `json:"sessionId"`
	}
	if err := cc.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": id, "flatten": true}, &att); err != nil {
		t.Fatal(err)
	}
	defer cc.send(ctx, "", "Target.detachFromTarget", map[string]any{"sessionId": att.SessionID})
	v, err := (&hiddenTab{cc: cc, id: id, sid: att.SessionID}).eval(ctx, expr)
	if err != nil {
		t.Fatalf("%s: %v", expr, err)
	}
	return v
}

// eventually tries until ok, for up to 15 seconds.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 150; i++ {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("never %s", what)
}

// An extension that turns up while someone watches the page alone gets its
// button then, and the button opens its popup as the view's tab.
func TestCastExtensionArrivesLate(t *testing.T) {
	mgr := testChrome(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := mgr.start(ctx, startOptions{Device: nativeDevice})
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
		T    string
		List []extensionInfo
		Tabs []castTab
	}
	until := func(what string, ok func(m msg) bool) {
		t.Helper()
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		for {
			_, data, err := c.Read(rctx)
			if err != nil {
				t.Fatalf("the view never %s: %v", what, err)
			}
			var m msg
			if json.Unmarshal(data, &m); ok(m) {
				return
			}
		}
	}
	until("said there are no extensions", func(m msg) bool { return m.T == "ext" && len(m.List) == 0 })
	id := loadStandIn(t, ctx, sessionCDP(t, ctx, s))
	until("offered the one that arrived", func(m msg) bool {
		return m.T == "ext" && len(m.List) == 1 && m.List[0].ID == id && m.List[0].Name == "Vault" && !m.List[0].Pending
	})
	b, _ := json.Marshal(castIn{T: "ext", ID: id})
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
	until("showed its popup", func(m msg) bool {
		for _, tb := range m.Tabs {
			if tb.Current && tb.URL == "chrome-extension://"+id+"/popup/index.html" {
				return true
			}
		}
		return false
	})
}

// extRequest makes one of a view's requests for its buttons.
func extRequest(t *testing.T, method, url, body string, header ...string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b)), resp.Header
}

// The buttons' endpoint: what it lists, and whom it answers.
func TestViewExtensionsHTTP(t *testing.T) {
	mgr := testChrome(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := mgr.start(ctx, startOptions{Device: nativeDevice})
	if err != nil {
		t.Fatal(err)
	}
	mgr.views = newViewTokens(time.Minute)
	views := httptest.NewServer(newViewHandler(mgr, "/nonexistent"))
	defer views.Close()
	tok, _ := mgr.views.issue(s.meta.ID)
	u := views.URL + "/view/" + tok + "/ext"

	if code, body, _ := extRequest(t, "GET", u, ""); code != 200 || body != `{"list":[]}` {
		t.Errorf("no extensions: %d %s", code, body)
	}
	id := loadStandIn(t, ctx, sessionCDP(t, ctx, s))
	// While an agent's action holds the session, too.
	s.mu.Lock()
	code, body, _ := extRequest(t, "GET", u, "")
	s.mu.Unlock()
	if want := fmt.Sprintf(`{"list":[{"id":%q,"name":"Vault"}]}`, id); code != 200 || body != want {
		t.Errorf("the list: %d %s, want %s", code, body, want)
	}
	if code, body, _ := extRequest(t, "POST", u, strings.Repeat("a", 32)); code != 404 || !strings.Contains(body, "not in this browser") {
		t.Errorf("an extension that is not there: %d %s", code, body)
	}
	if code, _, h := extRequest(t, "PUT", u, ""); code != http.StatusMethodNotAllowed || h.Get("Allow") != "GET, POST" {
		t.Errorf("PUT: %d %v", code, h)
	}
	// Another site's page is refused; the view as an app, which a browser
	// asks about first, is not.
	if code, _, _ := extRequest(t, "POST", u, id, "Sec-Fetch-Site", "cross-site"); code != http.StatusForbidden {
		t.Errorf("another site's POST: %d", code)
	}
	if code, _, h := extRequest(t, "OPTIONS", u, "", "Origin", "https://host.example"); code != 204 || h.Get("Access-Control-Allow-Methods") != "GET, POST" ||
		!strings.Contains(h.Get("Access-Control-Allow-Headers"), pasteAppHeader) {
		t.Errorf("a browser's question: %d %v", code, h)
	}
	if code, _, _ := extRequest(t, "GET", u, "", "Origin", "https://host.example", "Sec-Fetch-Site", "cross-site", pasteAppHeader, "app"); code != 200 {
		t.Errorf("the app's GET: %d", code)
	}
	s.mu.Lock()
	s.park()
	s.mu.Unlock()
	if code, body, _ := extRequest(t, "GET", u, ""); code != http.StatusConflict || !strings.Contains(body, "parked") {
		t.Errorf("a parked session: %d %s", code, body)
	}
}

// What was missing on 2027-01-02. In a headful session a site's sign-in
// popup covers the whole display with a window that has no toolbar, so the
// extension's icon is out of reach. The view's own button opens it in a
// window over the popup, with the keyboard in it, for typing and for a paste;
// closed, the popup is there again.
func TestExtensionOverSignInPopup(t *testing.T) {
	novnc, xvnc := os.Getenv("CHROMEMCP_TEST_NOVNC"), defaultXvnc()
	if novnc == "" || xvnc == "" {
		t.Skip("CHROMEMCP_TEST_NOVNC and an Xvnc are needed")
	}
	mgr := testChrome(t)
	mgr.cfg.Xvnc = xvnc
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/signin" {
			w.Write([]byte(`<!doctype html><title>Sign in</title><h1>Sign in with Example</h1><input id="i" type="password" autofocus>`))
			return
		}
		w.Write([]byte(`<!doctype html><title>Shop</title><h1>Shop</h1><input>`))
	}))
	defer site.Close()
	s, err := mgr.start(ctx, startOptions{Device: nativeDevice, Mode: modeHeadful})
	if err != nil {
		t.Fatal(err)
	}
	err = mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, s *session, tb *tab) error {
		return navigate(ctx, tb, site.URL, 20*time.Second)
	})
	if err != nil {
		t.Fatal(err)
	}
	cc := sessionCDP(t, ctx, s)
	id := loadStandIn(t, ctx, cc)
	shop := pagesAt(t, ctx, cc, site.URL)[0].TargetID
	pageEval(t, ctx, cc, shop, `(window.open('/signin', 'p', 'width=500,height=600'), '')`)
	eventually(t, "opened the sign-in popup", func() bool { return len(pagesAt(t, ctx, cc, "/signin")) == 1 })
	signin := pagesAt(t, ctx, cc, "/signin")[0].TargetID
	front := func(id target.ID) bool { return pageEval(t, ctx, cc, id, "String(document.hasFocus())") == "true" }
	eventually(t, "had the sign-in popup in front", func() bool { return front(signin) })
	if v := pageEval(t, ctx, cc, signin, "String(toolbar.visible)"); v != "false" {
		t.Errorf("the sign-in popup has a toolbar (%s): this test tests nothing", v)
	}

	// The viewer, at noVNC's page.
	mgr.views = newViewTokens(time.Minute)
	views := httptest.NewServer(newViewHandler(mgr, novnc))
	defer views.Close()
	tok, _ := mgr.views.issue(s.meta.ID)
	viewer, err := mgr.start(ctx, startOptions{Device: nativeDevice})
	if err != nil {
		t.Fatal(err)
	}
	at := func(actions ...chromedp.Action) {
		t.Helper()
		err := mgr.withTab(ctx, viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
			rctx, cancel := context.WithTimeout(tb.ctx, 20*time.Second)
			defer cancel()
			return chromedp.Run(rctx, actions...)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	shot := func(name string) {
		if dir := os.Getenv("CHROMEMCP_TEST_SHOTS"); dir != "" {
			time.Sleep(700 * time.Millisecond) // the picture is a moment behind
			at(chromedp.ActionFunc(func(ctx context.Context) error {
				b, err := page.CaptureScreenshot().Do(ctx)
				if err == nil {
					err = os.WriteFile(filepath.Join(dir, t.Name()+"-"+name+".png"), b, 0o644)
				}
				return err
			}))
		}
	}
	const button = "#chromemcp_exts button"
	at(chromedp.Navigate(views.URL+"/view/"+tok+"/vnc.html?autoconnect=1&resize=scale&path=ws"),
		chromedp.WaitVisible("#noVNC_container canvas", chromedp.ByQuery), chromedp.WaitVisible(button, chromedp.ByQuery))
	// noVNC's "Connecting" lies over the whole page and fades; a click before
	// it has gone is a click on that.
	eventually(t, "could press the button", func() (ok bool) {
		at(chromedp.Evaluate(`(() => { const b = document.querySelector('`+button+`'), r = b.getBoundingClientRect();
			return document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2) === b; })()`, &ok))
		return ok
	})
	shot("1-popup")
	popup := "chrome-extension://" + id + "/popup/index.html"
	at(chromedp.Click(button, chromedp.ByQuery))
	eventually(t, "opened the extension", func() bool { return len(pagesAt(t, ctx, cc, popup)) == 1 })
	vault := pagesAt(t, ctx, cc, popup)[0].TargetID
	eventually(t, "had the extension in front", func() bool { return front(vault) })
	shot("2-vault")

	// The keyboard went back to the screen, and from there to the extension.
	// (Not in the window's first milliseconds: TestAppViewExtensions.)
	time.Sleep(500 * time.Millisecond)
	field := func(id target.ID, sel string) string {
		return pageEval(t, ctx, cc, id, "document.querySelector('"+sel+"').value")
	}
	at(chromedp.KeyEvent("abc"))
	eventually(t, "typed into the extension", func() bool { return field(vault, "#pw") == "abc" })
	if code, msg := postPaste(t, views.URL+"/view/"+tok+"/paste", "def"); code != 200 {
		t.Errorf("a paste into the extension: %d %s", code, msg)
	}
	if v := field(vault, "#pw"); v != "abcdef" {
		t.Errorf("the extension's field holds %q", v)
	}
	if v := field(signin, "#i"); v != "" {
		t.Errorf("the sign-in popup was given %q", v)
	}

	if v := pageEval(t, ctx, cc, vault, "document.getElementById('page').textContent"); strings.Contains(v, "/signin") {
		t.Errorf("the extension sees %s from a window of its own: the view says it cannot", v)
	}

	// Behind the sign-in popup, the same window comes back.
	cc.call(ctx, "", "Target.activateTarget", map[string]any{"targetId": signin}, nil)
	eventually(t, "had the sign-in popup in front", func() bool { return front(signin) })
	at(chromedp.Click(button, chromedp.ByQuery))
	eventually(t, "had the extension over the popup", func() bool { return front(vault) })
	if n := len(pagesAt(t, ctx, cc, popup)); n != 1 {
		t.Errorf("%d windows of the extension", n)
	}

	// Closed, it leaves the popup as it was.
	cc.call(ctx, "", "Target.closeTarget", map[string]any{"targetId": vault}, nil)
	eventually(t, "had the sign-in popup again", func() bool { return front(signin) })
	shot("3-closed")

	// In the main window, which has a toolbar, it is the toolbar's own popup,
	// for the page there.
	cc.call(ctx, "", "Target.activateTarget", map[string]any{"targetId": shop}, nil)
	eventually(t, "had the main window in front", func() bool { return front(shop) })
	at(chromedp.Click(button, chromedp.ByQuery))
	fillFrom(t, ctx, cc, popup, shop, func() { shot("4-toolbar") })
}

// fillFrom has the extension's open popup fill the page it was opened for.
func fillFrom(t *testing.T, ctx context.Context, cc *cdpConn, popup string, site target.ID, shown func()) {
	t.Helper()
	eventually(t, "opened the popup", func() bool { return len(pagesAt(t, ctx, cc, popup)) == 1 })
	id := pagesAt(t, ctx, cc, popup)[0].TargetID
	where := pageEval(t, ctx, cc, site, "location.href")
	eventually(t, "had the popup see "+where, func() bool {
		return pageEval(t, ctx, cc, id, "document.getElementById('page').textContent") == where
	})
	if shown != nil {
		shown()
	}
	pageEval(t, ctx, cc, id, "(document.getElementById('fill').click(), '')")
	eventually(t, "filled the page", func() bool { return pageEval(t, ctx, cc, site, "document.querySelector('input').value") == "filled" })
	eventually(t, "closed the popup", func() bool { return len(pagesAt(t, ctx, cc, popup)) == 0 })
}

// At the screencast the button is the toolbar's too: the popup is for the
// page that was shown, whichever tab that is, and the view goes back there
// when it has closed. Where there is no toolbar it opens by itself, and the
// view says what that means.
func TestCastExtensionActsOnPage(t *testing.T) {
	mgr := testChrome(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<!doctype html><title>Page ` + r.URL.Path + `</title><input>`))
	}))
	defer site.Close()
	s, err := mgr.start(ctx, startOptions{Device: nativeDevice})
	if err != nil {
		t.Fatal(err)
	}
	err = mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, s *session, tb *tab) error {
		return navigate(ctx, tb, site.URL+"/one", 20*time.Second)
	})
	if err != nil {
		t.Fatal(err)
	}
	cc := sessionCDP(t, ctx, s)
	popup := "chrome-extension://" + loadStandIn(t, ctx, cc) + "/popup/index.html"
	// A second tab at the same address: only one of them is the page's.
	cc.call(ctx, "", "Target.createTarget", map[string]any{"url": site.URL + "/one"}, nil)
	eventually(t, "opened a second tab", func() bool { return len(pagesAt(t, ctx, cc, site.URL)) == 2 })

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
	var mu sync.Mutex
	var current castTab
	var exts int
	var note string
	go func() {
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var m struct {
				T, Msg string
				List   []extensionInfo
				Tabs   []castTab
			}
			json.Unmarshal(data, &m)
			mu.Lock()
			switch m.T {
			case "ext":
				exts = len(m.List)
			case "note":
				note = m.Msg
			case "tabs":
				current = castTab{}
				for _, tb := range m.Tabs {
					if tb.Current {
						current = tb
					}
				}
			}
			mu.Unlock()
		}
	}()
	shows := func(what string, ok func(tb castTab) bool) {
		t.Helper()
		eventually(t, "showed "+what, func() bool { mu.Lock(); defer mu.Unlock(); return ok(current) })
	}
	send := func(in castIn) {
		t.Helper()
		b, _ := json.Marshal(in)
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "offered the extension", func() bool { mu.Lock(); defer mu.Unlock(); return exts == 1 })
	press := castIn{T: "ext", ID: strings.Split(popup, "/")[2]}
	isPopup := func(tb castTab) bool { return tb.URL == popup }

	for _, pg := range pagesAt(t, ctx, cc, site.URL) {
		isPage := func(tb castTab) bool { return tb.ID == string(pg.TargetID) }
		send(castIn{T: "tab", ID: string(pg.TargetID)})
		shows("the page", isPage)
		// Going back to the page closes the popup, as at any toolbar.
		send(press)
		shows("the popup", isPopup)
		send(castIn{T: "tab", ID: string(pg.TargetID)})
		shows("the page", isPage)
		eventually(t, "closed the popup", func() bool { return len(pagesAt(t, ctx, cc, popup)) == 0 })
		// Pressed twice, it is open once.
		send(press)
		shows("the popup", isPopup)
		first := pagesAt(t, ctx, cc, popup)
		send(press)
		eventually(t, "opened the popup anew", func() bool {
			now := pagesAt(t, ctx, cc, popup)
			return len(now) == 1 && len(first) == 1 && now[0].TargetID != first[0].TargetID
		})
		shows("the popup", isPopup)
		fillFrom(t, ctx, cc, popup, pg.TargetID, nil)
		shows("the page after it", isPage)
	}
	mu.Lock()
	if note != "" {
		t.Errorf("the view says %q", note)
	}
	mu.Unlock()

	// A site's sign-in popup has no toolbar.
	pageEval(t, ctx, cc, pagesAt(t, ctx, cc, site.URL)[0].TargetID, `(window.open('/signin', 'p', 'width=500,height=600'), '')`)
	shows("the sign-in popup", func(tb castTab) bool { return strings.HasSuffix(tb.URL, "/signin") })
	send(press)
	shows("the extension by itself", isPopup)
	eventually(t, "said what that means", func() bool { mu.Lock(); defer mu.Unlock(); return note == extensionAlone("Vault") })
	send(castIn{T: "closetab", ID: string(pagesAt(t, ctx, cc, popup)[0].TargetID)})
	shows("the sign-in popup again", func(tb castTab) bool { return strings.HasSuffix(tb.URL, "/signin") })
}

// The view in the conversation has the button as soon as it shows anything,
// before control is taken, in both of its kinds; a press takes control.
func TestAppViewExtensions(t *testing.T) {
	modes := map[string]string{modeHeadless: "cast"}
	novnc := os.Getenv("CHROMEMCP_TEST_NOVNC")
	if novnc != "" && defaultXvnc() != "" {
		modes[modeHeadful] = "rfb"
	}
	for mode, kind := range modes {
		t.Run(kind, func(t *testing.T) {
			mgr := testChrome(t)
			mgr.cfg.Xvnc = defaultXvnc()
			mgr.cfg.MaxRunning = 3
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			h := newAppBase(t, ctx, mgr, mode, novnc, []string{"session_view"})
			cc := sessionCDP(t, ctx, h.s)
			id := loadStandIn(t, ctx, cc)
			h.openHost()
			h.until(0, "showed the browser", func(s appState) bool { return s.State == "live" && s.Kind == kind })
			st := h.until(0, "had the button", func(s appState) bool { return s.Exts == "Vault" })
			if st.Control != "0" {
				t.Errorf("control taken unasked: %+v", st)
			}
			h.shot("watching")
			// With the mouse: a press from a script would not bring the
			// keyboard to the view's frame, as a person's does.
			var p struct{ X, Y float64 }
			h.host(`(() => { const f = document.querySelector('iframe').getBoundingClientRect(), b = window.__apps[0].extAt; return {X: f.left + b.x, Y: f.top + b.y}; })()`, &p)
			h.input(chromedp.MouseClickXY(p.X, p.Y))
			h.until(0, "took control", func(s appState) bool { return s.Control == "1" })
			popup := "chrome-extension://" + id + "/popup/index.html"
			eventually(t, "opened the extension", func() bool { return len(pagesAt(t, ctx, cc, popup)) == 1 })
			vault := pagesAt(t, ctx, cc, popup)[0].TargetID
			eventually(t, "had the extension in front", func() bool { return pageEval(t, ctx, cc, vault, "String(document.hasFocus())") == "true" })
			if kind == "cast" {
				h.until(0, "showed the extension", func(s appState) bool { return strings.HasPrefix(s.URL, popup) })
			}
			// Not in the window's first milliseconds, where no person types
			// and the display still loses a key.
			time.Sleep(500 * time.Millisecond)
			h.input(chromedp.KeyEvent("abc"))
			eventually(t, "typed into the extension", func() bool { return pageEval(t, ctx, cc, vault, "document.getElementById('pw').value") == "abc" })
			h.shot("vault")
		})
	}
}

// extensionNode is a manager with a node, this machine, for device "extnode",
// and the node's directory of sessions.
func extensionNode(t *testing.T) (*manager, string) {
	t.Helper()
	exe := defaultChrome()
	if exe == "" || os.Getenv("CHROMEMCP_TEST_NO_CHROME") != "" {
		t.Skip("no Chrome on PATH")
	}
	if os.Getenv("CHROMEMCP_NO_SANDBOX") == "1" {
		t.Skip("a node always runs Chrome sandboxed")
	}
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	// Not t.TempDir, which fails the test over a file that Chrome's helpers
	// write while it is being removed: they outlive the browser by a moment.
	nodeDir, err := os.MkdirTemp("", "extnode")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for i := 0; i < 50 && os.RemoveAll(nodeDir) != nil; i++ {
			time.Sleep(100 * time.Millisecond)
		}
	})
	_, n, _ := testNode(t, &nodeConfig{SessionsDir: nodeDir, Chrome: exe, PortLow: port, PortHigh: port, MaxRunning: 1})
	dev := *deviceProfiles[nativeDevice]
	dev.Name, dev.OS, dev.FontsPlan, dev.FontFamilies = "extnode", hostOS, nil, nil
	deviceProfiles["extnode"] = &dev
	t.Cleanup(func() { delete(deviceProfiles, "extnode") })
	mgr, err := newManager(&managerConfig{
		SessionsDir: filepath.Join(t.TempDir(), "sessions"), IdentitiesDir: filepath.Join(t.TempDir(), "identities"),
		Chrome: exe, ViewportW: 900, ViewportH: 600, MaxRunning: 2, Nodes: []*nodeClient{n},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.shutdown)
	return mgr, nodeDir
}

// identityWith saves an identity whose profile holds an extension.
func identityWith(t *testing.T, mgr *manager, name, ext string) {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "profile", "Profile 1", "Extensions", ext, "8.12.50_0"), 0o700)
	if _, err := mgr.identities.save(name, "", "s-1", "windows", dir, false); err != nil {
		t.Fatal(err)
	}
}

// A node's Chrome drops the extensions of an identity saved elsewhere, so
// the session names them for it to install again, without being asked to.
// (Chrome on Linux reads no such file, so here the view keeps saying that
// the extension is on its way.)
func TestNodeCarriesExtensions(t *testing.T) {
	extensionsWait = 200 * time.Millisecond
	t.Cleanup(func() { extensionsWait = 20 * time.Second })
	mgr, nodeDir := extensionNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	id := knownExtensions["1password"]
	identityWith(t, mgr, "with", id)
	identityWith(t, mgr, "without", "Temp")
	app := &mcpApp{mgr: mgr}
	start := func(identity string) (*session, string) {
		t.Helper()
		res, _, err := app.sessionStart(ctx, nil, sessionStartIn{Device: "extnode", Identity: identity})
		if err != nil {
			t.Fatal(err)
		}
		words := res.Content[0].(*mcp.TextContent).Text
		sid := words[strings.Index(words, "s-"):]
		s, err := mgr.get(strings.Fields(sid)[0])
		if err != nil {
			t.Fatal(err)
		}
		return s, words
	}
	named := func(s *session) bool {
		_, err := os.Stat(filepath.Join(nodeDir, s.meta.ID, "profile", "External Extensions", id+".json"))
		return err == nil
	}

	s, words := start("without")
	if named(s) || len(s.meta.Extensions) != 0 || strings.Contains(words, "1password") {
		t.Errorf("an identity with no extension was given one: %v\n%s", s.meta.Extensions, words)
	}
	s, words = start("with")
	if !named(s) || len(s.meta.Extensions) != 1 {
		t.Errorf("the identity's extension is not named for the node's Chrome: %v", s.meta.Extensions)
	}
	if !strings.Contains(words, "extensions (1password): part of the identity, still being installed") || strings.Contains(words, "welcome tab") {
		t.Errorf("session_start says:\n%s", words)
	}
	mgr.views = newViewTokens(time.Minute)
	views := httptest.NewServer(newViewHandler(mgr, "/nonexistent"))
	defer views.Close()
	tok, _ := mgr.views.issue(s.meta.ID)
	code, body, _ := extRequest(t, "GET", views.URL+"/view/"+tok+"/ext", "")
	if want := `{"list":[{"id":"` + id + `","name":"1Password","pending":true}]}`; code != 200 || body != want {
		t.Errorf("the view's buttons: %d %s, want %s", code, body, want)
	}
}

// The first page of such a session waits for the extension to be on. Chrome
// gives a page loaded before that none of the extension's scripts, and then
// 1Password could not fill GitHub's sign-in (2027-01-02).
func TestNodeFirstPageHasExtensions(t *testing.T) {
	mgr, _ := extensionNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir, id := standIn(t)
	was := knownExtensions["1password"]
	knownExtensions["1password"] = id
	t.Cleanup(func() {
		mgr.shutdown() // which still reads it
		knownExtensions["1password"] = was
	})
	identityWith(t, mgr, "late", id)
	var asked atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.Write([]byte(`<!doctype html><title>Sign in</title><input>`))
	}))
	defer site.Close()
	type started struct {
		words string
		err   error
	}
	done := make(chan started, 1)
	go func() {
		res, _, err := (&mcpApp{mgr: mgr}).sessionStart(ctx, nil, sessionStartIn{Device: "extnode", Identity: "late", URL: site.URL})
		if err != nil {
			done <- started{err: err}
			return
		}
		done <- started{words: res.Content[0].(*mcp.TextContent).Text}
	}()
	eventually(t, "started the session", func() bool { l := mgr.list(); return len(l) == 1 && l[0].cdpURL.Load() != nil })
	cc := sessionCDP(t, ctx, mgr.list()[0])
	time.Sleep(time.Second)
	if n := asked.Load(); n != 0 {
		t.Errorf("the page was opened before the extension was on")
	}
	if err := cc.call(ctx, "", "Extensions.loadUnpacked", map[string]any{"path": dir}, nil); err != nil {
		t.Skipf("this Chrome loads no extension over DevTools: %v", err)
	}
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	if !strings.Contains(r.words, "part of the identity, on, and signed in") {
		t.Errorf("session_start says:\n%s", r.words)
	}
	pages := pagesAt(t, ctx, cc, site.URL)
	if len(pages) != 1 {
		t.Fatalf("%d pages of the site", len(pages))
	}
	if v := pageEval(t, ctx, cc, pages[0].TargetID, "document.documentElement.dataset.vault || 'none'"); v != "here" {
		t.Errorf("the extension's script in the page: %s", v)
	}
}
