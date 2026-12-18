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
