package main

// Browser extensions in a session: a password manager's, in practice.
//
// An extension is part of a profile, so it is part of an identity: the owner
// installs it once in a headful session, signs in to it through the live
// view, and identity_save keeps it. Three things here make that work.
//
// Installing. On this server's own Chrome the owner installs from the Chrome
// Web Store through the live view, whose noVNC screen shows Chrome's own
// "Add extension" prompt. A node's session has no such screen (castview.go
// shows the page alone), so there Chrome is told to install it itself: a
// file in the profile's "External Extensions" directory names the store's
// update URL, which Chrome on macOS reads from the profile (on Linux only a
// system-wide directory does that, for every profile on the machine).
// Chrome downloads the extension at startup and leaves it disabled, for a
// person to turn on in chrome://extensions; enableExtensions flips that
// switch, on a tab nobody sees. The file stays in the profile: Chrome
// removes an extension whose file has gone.
//
// Carrying one to a node. Chrome on a Mac trusts a profile's list of
// extensions only if that machine signed it. In a profile saved on this
// server nothing did, so Chrome there starts by resetting the list, and then
// deletes the extensions; what they had stored (1Password's account, still
// locked) it leaves alone. So a node's session has the extensions its
// identity holds named for install like ones asked for (session.go's start),
// and each finds its own data again. Chrome runs an extension's scripts only
// in pages loaded since it came on, so session_start waits a little for that
// before it opens a page: in one that was first, a password manager shows
// nothing in the login fields and has nothing to fill them with.
//
// Reaching one at the live view. Chrome's toolbar is not always in the
// picture: a view of the page alone has none, and in a headful session a
// site's sign-in popup covers the display with a window that has none
// either. So every view has a button of its own per extension, which does
// what the toolbar's does (pressExtension): the popup is for the page in
// front, which a password manager can then fill, and it closes when that
// page is gone back to. A view that shows tabs shows it as one (castview.go).
//
// Chrome refuses that in a window with no toolbar. There the popup opens by
// itself, as an ordinary tab, which will do to unlock a password manager but
// not to have it fill the page: a popup in a tab takes that tab for the page.
// On a display it gets a small window over whatever is there
// (openExtensionWindow), which closed again leaves that as it was: in the
// main window it would bring that up over the sign-in popup, with no window
// manager to get the popup back.
//
// Updating. Chrome fetches extensions, and their updates, only when it may
// use the network in the background, which launchChrome's command line
// otherwise forbids. A profile with an extension gets a Chrome that may
// (chrome.go).
//
// Keeping the agent out. An extension's own pages -- a password manager's
// popup opened as a tab, its unlock or passkey prompt -- are the person's.
// The session does not adopt them as tabs and refuses to navigate to one
// (session.go's syncTabs, browser.go), so the browser tools neither read
// nor click them. That is a courtesy and not a wall: the agent still drives
// the pages the extension fills in, and the DevTools passthrough reaches
// everything. What an agent can get at is bounded by what the extension was
// signed in to.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/chromedp/cdproto"
	"github.com/chromedp/cdproto/target"
)

// knownExtensions are the extensions session_start's extensions accepts,
// by the name an agent gives: their Chrome Web Store ids.
var knownExtensions = map[string]string{
	"1password": "aeblfdkhhhdcdjpifhhbdiojplfjncoa",
}

// extensionLabels are their names as a person knows them, for a view to
// show before Chrome has the extension to ask.
var extensionLabels = map[string]string{
	"1password": "1Password",
}

// webStoreUpdateURL is where Chrome fetches a store extension from.
const webStoreUpdateURL = "https://clients2.google.com/service/update2/crx"

// nodeFeatureExtensions is what a node's /v1/info lists once its Chrome may
// fetch the extensions a profile names (chrome.go).
const nodeFeatureExtensions = "extensions"

var extensionIDRe = regexp.MustCompile(`^[a-p]{32}$`)

func knownExtensionNames() []string {
	names := make([]string, 0, len(knownExtensions))
	for n := range knownExtensions {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// resolveExtensions checks the names an agent gave and returns them
// lowercased, each once.
func resolveExtensions(names []string) ([]string, error) {
	var out []string
	for _, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" {
			continue
		}
		if _, ok := knownExtensions[n]; !ok {
			return nil, fmt.Errorf("extension %q: this server installs %s", n, strings.Join(knownExtensionNames(), ", "))
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, nil
}

// extensionStoreURL is the extension's page in the Chrome Web Store.
func extensionStoreURL(name string) string {
	return "https://chromewebstore.google.com/detail/" + knownExtensions[name]
}

// errExtensionPage is what a tool says when asked to open one.
var errExtensionPage = errors.New("a browser extension's own pages are the owner's to use, at the live view (session_view): its buttons open an extension's popup")

// extensionPage reports whether the URL is an extension's own page.
func extensionPage(u string) bool { return strings.HasPrefix(u, "chrome-extension://") }

// profileExtensions returns the known extensions installed in the profile,
// by name: in any of its profiles, as for profileHasExtensions.
func profileExtensions(profileDir string) []string {
	var names []string
	for _, n := range knownExtensionNames() {
		dirs, _ := filepath.Glob(filepath.Join(profileDir, "*", "Extensions", knownExtensions[n]))
		for _, d := range dirs {
			if fi, err := os.Stat(d); err == nil && fi.IsDir() {
				names = append(names, n)
				break
			}
		}
	}
	return names
}

// profileHasExtensions reports whether the profile holds an extension, or
// names one for Chrome to install.
func profileHasExtensions(profileDir string) bool {
	if ents, err := os.ReadDir(filepath.Join(profileDir, "External Extensions")); err == nil {
		for _, e := range ents {
			if extensionIDRe.MatchString(strings.TrimSuffix(e.Name(), ".json")) {
				return true
			}
		}
	}
	// In any of its profiles: "Default" is only the first. An identity
	// whose owner signed Chrome itself in to an account is used from
	// "Profile 1", and that is where its extensions are.
	dirs, _ := filepath.Glob(filepath.Join(profileDir, "*", "Extensions", "*"))
	for _, d := range dirs {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() && extensionIDRe.MatchString(filepath.Base(d)) {
			return true
		}
	}
	return false
}

// writeExternalExtensions names the extensions for Chrome to install into
// the profile, from the store.
func writeExternalExtensions(profileDir string, names []string) error {
	dir := filepath.Join(profileDir, "External Extensions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(map[string]string{"external_update_url": webStoreUpdateURL})
	for _, n := range names {
		id, ok := knownExtensions[n]
		if !ok {
			return fmt.Errorf("extension %q is not one this server installs", n)
		}
		if err := os.WriteFile(filepath.Join(dir, id+".json"), b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// extensionInfo is an extension with a toolbar popup, as the live view
// offers it.
type extensionInfo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Popup string `json:"-"` // the popup's path within the extension
	// Pending says Chrome has yet to install it, so there is nothing to open.
	Pending bool `json:"pending,omitempty"`
}

func (e extensionInfo) popupURL() string { return "chrome-extension://" + e.ID + "/" + e.Popup }

// withPending adds to a listing the extensions a node's session is to have
// and its Chrome has not installed yet.
func (s *session) withPending(list []extensionInfo) []extensionInfo {
	if list == nil {
		list = []extensionInfo{} // JSON's [], not null
	}
	if s.meta.Node == "" {
		return list // installed by the owner, from Chrome's own prompt
	}
	for _, n := range s.meta.Extensions {
		id := knownExtensions[n]
		if !slices.ContainsFunc(list, func(e extensionInfo) bool { return e.ID == id }) {
			list = append(list, extensionInfo{ID: id, Name: extensionLabels[n], Pending: true})
		}
	}
	return list
}

// hiddenTab is a tab of Chrome's that no window shows and that is not a
// page target, so neither the session nor a live view takes it for one of
// the person's: where this server asks Chrome's own pages a question.
type hiddenTab struct {
	cc  *cdpConn
	id  target.ID
	sid target.SessionID
}

func openHiddenTab(ctx context.Context, cc *cdpConn, url string) (*hiddenTab, error) {
	var created struct {
		TargetID target.ID `json:"targetId"`
	}
	if err := cc.call(ctx, "", "Target.createTarget", map[string]any{"url": url, "hidden": true}, &created); err != nil {
		return nil, err
	}
	var att struct {
		SessionID target.SessionID `json:"sessionId"`
	}
	if err := cc.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": created.TargetID, "flatten": true}, &att); err != nil {
		cc.send(ctx, "", "Target.closeTarget", map[string]any{"targetId": created.TargetID})
		return nil, err
	}
	return &hiddenTab{cc: cc, id: created.TargetID, sid: att.SessionID}, nil
}

func (h *hiddenTab) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	<-h.cc.send(ctx, "", "Target.closeTarget", map[string]any{"targetId": h.id})
}

// eval evaluates an expression that yields a string (or a promise of one).
func (h *hiddenTab) eval(ctx context.Context, expr string) (string, error) {
	var res struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	err := h.cc.call(ctx, h.sid, "Runtime.evaluate", map[string]any{
		"expression": expr, "awaitPromise": true, "returnByValue": true, "userGesture": true}, &res)
	if err != nil {
		return "", err
	}
	if e := res.ExceptionDetails; e != nil {
		return "", errors.New(strings.TrimSpace(e.Text + " " + e.Exception.Description))
	}
	s, _ := res.Result.Value.(string)
	return s, nil
}

// enableExtensionJS asks chrome://extensions about one extension and turns
// it on if it is there and off: what its switch on that page does.
const enableExtensionJS = `new Promise(r => {
  if (!self.chrome || !chrome.management) return r('loading');
  chrome.management.get(%[1]s, e => {
    if (chrome.runtime.lastError || !e) return r('absent');
    if (e.enabled) return r('enabled');
    chrome.management.setEnabled(%[1]s, true, () => r(chrome.runtime.lastError ? 'error: ' + chrome.runtime.lastError.message : 'enabled'));
  });
})`

// enableExtensions waits for Chrome to install the extensions the profile's
// External Extensions names and turns each on, which Chrome leaves to a
// person. On a connection of its own, so nothing waits on it.
func enableExtensions(ctx context.Context, wsURL string, names []string, logf func(string, ...any)) error {
	cc, err := dialCDP(ctx, wsURL, logf)
	if err != nil {
		return err
	}
	defer cc.close()
	go cc.events(func(*cdproto.Message) {})
	tab, err := openHiddenTab(ctx, cc, "chrome://extensions/")
	if err != nil {
		return fmt.Errorf("opening chrome://extensions: %w", err)
	}
	defer tab.close()
	left := append([]string(nil), names...)
	for {
		for i := 0; i < len(left); {
			idJSON, _ := json.Marshal(knownExtensions[left[i]])
			st, err := tab.eval(ctx, fmt.Sprintf(enableExtensionJS, idJSON))
			if err != nil {
				return err
			}
			switch {
			case st == "enabled":
				left = append(left[:i], left[i+1:]...)
				continue
			case strings.HasPrefix(st, "error"):
				return fmt.Errorf("turning %s on: %s", left[i], st)
			}
			i++
		}
		if len(left) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: Chrome has not installed it: %w", strings.Join(left, ", "), ctx.Err())
		case <-cc.closed:
			return errors.New("the browser closed")
		case <-time.After(2 * time.Second):
		}
	}
}

// extensionsWait is how long session_start holds the first page back for a
// node's Chrome to install what the identity had.
var extensionsWait = 20 * time.Second

// waitExtensions reports whether the extensions a node's Chrome was to
// install are on, waiting a while for it. It is for the session's start.
func (s *session) waitExtensions(ctx context.Context) bool {
	s.mu.Lock()
	on := s.extsOn
	s.mu.Unlock()
	if on == nil {
		return false
	}
	select {
	case err := <-on:
		return err == nil
	case <-time.After(extensionsWait):
	case <-ctx.Done():
	}
	return false
}

const listExtensionsJS = `new Promise(r => {
  if (!self.chrome || !chrome.management) return r('');
  chrome.management.getAll(l => r(JSON.stringify((l || []).filter(e => e.type === 'extension' && e.enabled).map(e => ({id: e.id, name: e.shortName || e.name})))));
})`

const manifestPopupJS = `(() => {
  try { const m = JSON.parse(document.body.innerText); return ((m.action || m.browser_action || {}).default_popup) || ''; } catch (_) { return ''; }
})()`

// listExtensions returns the profile's enabled extensions that have a
// toolbar popup: what a live view with no toolbar offers as buttons.
func listExtensions(ctx context.Context, cc *cdpConn) ([]extensionInfo, error) {
	tab, err := openHiddenTab(ctx, cc, "chrome://extensions/")
	if err != nil {
		return nil, err
	}
	var list string
	for i := 0; i < 20 && list == ""; i++ {
		if list, err = tab.eval(ctx, listExtensionsJS); err != nil {
			break
		}
		if list == "" {
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
	}
	tab.close()
	if err != nil {
		return nil, err
	}
	var all []extensionInfo
	json.Unmarshal([]byte(list), &all)
	var out []extensionInfo
	for _, e := range all {
		if !extensionIDRe.MatchString(e.ID) {
			continue
		}
		// The manifest is the one place the popup's path is written, and a
		// tab may open any file of an extension.
		mt, err := openHiddenTab(ctx, cc, "chrome-extension://"+e.ID+"/manifest.json")
		if err != nil {
			continue
		}
		for i := 0; i < 30; i++ {
			// The tab starts on about:blank; wait for the manifest itself.
			st, err := mt.eval(ctx, `location.protocol === 'chrome-extension:' && document.readyState === 'complete' ? 'ready' : ''`)
			if err != nil {
				break
			}
			if st == "ready" {
				e.Popup, _ = mt.eval(ctx, manifestPopupJS)
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		mt.close()
		e.Popup = strings.TrimPrefix(e.Popup, "/")
		if e.Popup == "" || strings.Contains(e.Popup, "://") {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// pressExtension does what a click on an extension's toolbar button does, on
// the tab that shows the page: the page comes to the front, its tab becomes
// the one the extension may act on, and the popup opens over it. It fails in
// a window with no toolbar, and on a Chrome too old to be asked.
//
// Chrome wants the tab, which is a target of its own and not the page's. A
// tab names its page when asked to attach to what belongs to it, so each is
// asked, on a connection made for this.
func pressExtension(ctx context.Context, wsURL, id string, page target.ID) error {
	cc, err := dialCDP(ctx, wsURL, logf)
	if err != nil {
		return err
	}
	defer cc.close()
	found := make(chan target.SessionID, 1)
	go cc.events(func(m *cdproto.Message) {
		var ev target.EventAttachedToTarget
		if m.Method != "Target.attachedToTarget" || m.SessionID == "" || json.Unmarshal(m.Params, &ev) != nil ||
			ev.TargetInfo == nil || ev.TargetInfo.TargetID != page {
			return
		}
		select {
		case found <- m.SessionID:
		default:
		}
	})
	attach := func(t target.ID) (target.SessionID, error) {
		var a struct {
			SessionID target.SessionID `json:"sessionId"`
		}
		err := cc.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": t, "flatten": true}, &a)
		return a.SessionID, err
	}
	sid, err := attach(page)
	if err != nil {
		return err
	}
	// The popup is for its window's front tab, whichever tab is named.
	if err := cc.call(ctx, sid, "Page.bringToFront", nil, nil); err != nil {
		return err
	}
	var res target.GetTargetsReturns
	if err := cc.call(ctx, "", "Target.getTargets", map[string]any{"filter": []any{map[string]any{"type": "tab"}}}, &res); err != nil {
		return err
	}
	tabs := map[target.SessionID]target.ID{}
	for _, info := range res.TargetInfos {
		sid, err := attach(info.TargetID)
		if err != nil {
			continue // closed meanwhile
		}
		tabs[sid] = info.TargetID
		cc.send(ctx, sid, "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": false, "flatten": true})
	}
	select {
	case sid := <-found:
		return cc.call(ctx, "", "Extensions.triggerAction", map[string]any{"id": id, "targetId": tabs[sid]}, nil)
	case <-time.After(5 * time.Second):
		return errors.New("the page's tab was not found")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// frontPage returns the page a display shows in front, if that is a site's:
// the one with the focus, or when none has it (the address bar may), the
// only one in sight.
func frontPage(ctx context.Context, cc *cdpConn) target.ID {
	var res target.GetTargetsReturns
	if err := cc.call(ctx, "", "Target.getTargets", nil, &res); err != nil {
		return ""
	}
	var seen []target.ID
	for _, info := range res.TargetInfos {
		if info.Type != "page" || (internalTarget(info) && !extensionPage(info.URL)) {
			continue
		}
		var a struct {
			SessionID target.SessionID `json:"sessionId"`
		}
		if err := cc.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": info.TargetID, "flatten": true}, &a); err != nil {
			continue
		}
		var at struct{ Focus, Seen bool }
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second) // a page stuck in a script
		err := evalIsolated(pctx, cc, a.SessionID, info.TargetID, `({Focus: document.hasFocus(), Seen: document.visibilityState === 'visible'})`, &at)
		cancel()
		cc.send(ctx, "", "Target.detachFromTarget", map[string]any{"sessionId": a.SessionID})
		switch {
		case err != nil:
		case at.Focus && extensionPage(info.URL):
			return ""
		case at.Focus:
			return info.TargetID
		case at.Seen && !extensionPage(info.URL):
			seen = append(seen, info.TargetID)
		}
	}
	if len(seen) == 1 {
		return seen[0]
	}
	return ""
}

// extensionAlone is what to tell the person when an extension's popup could
// only be opened by itself.
func extensionAlone(name string) string {
	return name + " opened by itself and cannot see the page. Unlock it here, then use its menu in the page's login fields."
}

// The window an extension's popup gets on a display: Chrome's largest popup,
// with a window's top on it.
const (
	extensionWindowW = 800
	extensionWindowH = 600 + headfulChromeHeight
)

// openExtensionWindow shows an extension's popup on a headful session's
// display, w by h: the window it already has, brought to the front, or a new
// one over whatever is there, at the right, where its icon would be.
func openExtensionWindow(ctx context.Context, cc *cdpConn, e extensionInfo, w, h int) error {
	var res target.GetTargetsReturns
	if err := cc.call(ctx, "", "Target.getTargets", nil, &res); err != nil {
		return err
	}
	for _, info := range res.TargetInfos {
		if info.Type == "page" && strings.HasPrefix(info.URL, e.popupURL()) {
			return cc.call(ctx, "", "Target.activateTarget", map[string]any{"targetId": info.TargetID}, nil)
		}
	}
	ww, wh := min(extensionWindowW, w), min(extensionWindowH, h)
	return cc.call(ctx, "", "Target.createTarget", map[string]any{"url": e.popupURL(), "newWindow": true,
		"left": w - ww, "top": min(headfulChromeHeight, h-wh), "width": ww, "height": wh}, nil)
}

// extensions serves the buttons of a view that shows a display:
// GET /view/<tok>/ext lists the extensions, and a POST of one's id opens it;
// its reply, if any, is for the person.
func (h *viewHandler) extensions(w http.ResponseWriter, r *http.Request, sid string) {
	w.Header().Set("Cache-Control", "no-store")
	if !viewRequest(w, r, http.MethodGet, http.MethodPost) {
		return
	}
	s, err := h.mgr.get(sid)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	wsURL := s.cdpURL.Load() // not s.mu: an agent may be waiting for this sign-in
	if wsURL == nil {
		http.Error(w, "the session is parked; any browser tool resumes it, then reload this page", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	cc, err := dialCDP(ctx, *wsURL, logf)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer cc.close()
	go cc.events(func(*cdproto.Message) {})
	list, err := listExtensions(ctx, cc)
	if err != nil {
		http.Error(w, "the extensions could not be listed: "+err.Error(), http.StatusBadGateway)
		return
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"list": s.withPending(list)})
		return
	}
	id, _ := io.ReadAll(io.LimitReader(r.Body, 64))
	i := slices.IndexFunc(list, func(e extensionInfo) bool { return e.ID == string(id) })
	if i < 0 {
		http.Error(w, "That extension is not in this browser any more.", http.StatusNotFound)
		return
	}
	s.touch()
	go s.frontMoved()
	if front := frontPage(ctx, cc); front != "" {
		err := pressExtension(ctx, *wsURL, list[i].ID, front)
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		logf("session %s: %s opens by itself: %v", sid, list[i].Name, err)
	}
	if err := openExtensionWindow(ctx, cc, list[i], s.meta.Width, s.meta.Height+headfulChromeHeight); err != nil {
		http.Error(w, list[i].Name+" could not be opened: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, extensionAlone(list[i].Name))
}

// extensionsViewJS puts the buttons on the noVNC page: small tabs at the foot
// of its left edge, clear of noVNC's own panel, which opens from the middle
// of that edge and is open when the page loads. A press leaves the keyboard
// with the screen, for the password that follows.
const extensionsViewJS = `function chromemcpExtensions(say) {
  const box = document.createElement('div'); box.id = 'chromemcp_exts';
  Object.assign(box.style, {position: 'fixed', left: '0', bottom: '12px', zIndex: '9', display: 'flex', flexDirection: 'column', gap: '6px'});
  document.body.append(box);
  const open = x => fetch('ext', {method: 'POST', body: x.id, headers: {'Content-Type': 'text/plain; charset=utf-8'}})
    .then(r => r.text(), e => x.name + ' could not be opened: ' + e.message).then(say);
  const load = () => fetch('ext').then(r => r.ok ? r.json() : {list: []}).then(m => {
    box.replaceChildren(...m.list.filter(x => !x.pending).map(x => {
      const b = document.createElement('button'); b.type = 'button'; b.textContent = x.name;
      b.title = 'Open ' + x.name + ' for the page in front, as its toolbar button does';
      Object.assign(b.style, {writingMode: 'vertical-rl', minWidth: '0', margin: '0', padding: '10px 4px', border: '0', borderRadius: '0 6px 6px 0', cursor: 'pointer',
        background: 'rgb(83,99,122)', color: '#fff', font: '12px/1.3 system-ui, sans-serif', boxShadow: '0 1px 4px rgba(0,0,0,.4)'});
      b.addEventListener('mousedown', e => e.preventDefault());
      b.addEventListener('click', () => {
        const c = document.querySelector('#noVNC_container canvas'); if (c) c.focus({preventScroll: true});
        open(x);
      });
      return b;
    }));
  }, () => {});
  load();
  // One installed since, from the store in this very view.
  window.addEventListener('focus', () => { if (!box.children.length) load(); });
}`
