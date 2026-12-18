package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/webauthn"
	"github.com/chromedp/chromedp"
	"github.com/coder/websocket"
)

func TestKeysOriginOK(t *testing.T) {
	for origin, want := range map[string]bool{
		"https://accounts.google.com": true,
		"http://localhost:8080":       true,
		"http://example.com":          false,
		"http://127.0.0.1:8080":       false,
		"null":                        false,
		"chrome-extension://abc":      false,
		"":                            false,
	} {
		if got := keysOriginOK(origin); got != want {
			t.Errorf("%q: got %v, want %v", origin, got, want)
		}
	}
}

func TestKeysOn(t *testing.T) {
	mgr := &manager{cfg: &managerConfig{}}
	for _, tt := range []struct {
		meta sessionMeta
		want bool
	}{
		{sessionMeta{Mode: modeHeadless}, false},
		{sessionMeta{Mode: modeHeadful}, true},
		{sessionMeta{Mode: modeHeadless, Identity: "me"}, true},
		{sessionMeta{Mode: modeHeadful, Identity: "me", NoPasskeys: true}, false},
	} {
		s := &session{mgr: mgr, meta: tt.meta}
		if got := s.keysOn(); got != tt.want {
			t.Errorf("%+v: got %v, want %v", tt.meta, got, tt.want)
		}
	}
}

// keysTestSession is a session on a page at http://localhost (an origin
// WebAuthn accepts), with the base of its view URLs.
func keysTestSession(t *testing.T, ctx context.Context, mgr *manager, opt ...string) (*session, string) {
	t.Helper()
	mode, novnc := modeHeadless, "/nonexistent"
	if len(opt) == 2 {
		mode, novnc = opt[0], opt[1]
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<!doctype html><title>Keys</title><button id="b">b</button>`))
	}))
	t.Cleanup(page.Close)
	s, err := mgr.start(ctx, startOptions{Device: nativeDevice, Mode: mode})
	if err != nil {
		t.Fatal(err)
	}
	err = mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, s *session, tb *tab) error {
		return navigate(ctx, tb, strings.Replace(page.URL, "127.0.0.1", "localhost", 1), 20*time.Second)
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.views = newViewTokens(time.Minute)
	views := httptest.NewServer(newViewHandler(mgr, novnc))
	t.Cleanup(views.Close)
	tok, _ := mgr.views.issue(s.meta.ID)
	return s, strings.Replace(views.URL, "127.0.0.1", "localhost", 1) + "/view/" + tok
}

// virtualKey gives the tab's Chrome a security key that answers by itself.
func virtualKey(t *testing.T, ctx context.Context, mgr *manager, sessionID string) {
	t.Helper()
	err := mgr.withTab(ctx, sessionID, "", func(ctx context.Context, _ *session, tb *tab) error {
		return chromedp.Run(tb.ctx, chromedp.ActionFunc(func(ctx context.Context) error {
			if err := webauthn.Enable().Do(ctx); err != nil {
				return err
			}
			_, err := webauthn.AddVirtualAuthenticator(&webauthn.VirtualAuthenticatorOptions{
				Protocol: webauthn.AuthenticatorProtocolCtap2, Transport: webauthn.AuthenticatorTransportUsb,
				HasUserVerification: true, IsUserVerified: true, AutomaticPresenceSimulation: true,
			}).Do(ctx)
			return err
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
}

// What the test page asks, and what it reports of the answer. "own" tells a
// credential this server built (its fields are its own) from Chrome's.
const keysAskJS = `(async (kind, opts) => {
  const b = n => Uint8Array.from({length: n}, (_, i) => i + 1);
  const hex = buf => buf ? Array.from(new Uint8Array(buf)).join(',') : '';
  const pk = kind === 'create'
    ? {challenge: b(16), rp: {id: 'localhost', name: 'Test'}, user: {id: b(4), name: 'u', displayName: 'U'},
       pubKeyCredParams: [{type: 'public-key', alg: -7}], timeout: opts.timeout}
    : {challenge: b(16), rpId: 'localhost', timeout: opts.timeout, userVerification: 'preferred',
       allowCredentials: opts.allow ? [{type: 'public-key', id: Uint8Array.from(opts.allow)}] : [{type: 'public-key', id: b(8).buffer}],
       extensions: {prf: {eval: {first: new DataView(b(32).buffer, 30)}}}};
  // Whoever takes the request reads publicKey off the options: the relay
  // once, to decide, and Chrome itself when the call becomes its own.
  let reads = 0;
  const o = {get publicKey() { reads++; return pk; }};
  if (opts.mediation) o.mediation = opts.mediation;
  if (opts.abortAfter) { const ac = new AbortController(); o.signal = ac.signal; setTimeout(() => ac.abort(), opts.abortAfter); }
  try {
    const c = await navigator.credentials[kind](o);
    const r = c.response, x = c.getClientExtensionResults();
    return {ok: true, reads, own: Object.getOwnPropertyNames(c).includes('rawId'), id: c.id, raw: hex(c.rawId), type: c.type,
      rawBytes: Array.from(new Uint8Array(c.rawId)),
      isCred: c instanceof PublicKeyCredential,
      isResp: r instanceof (kind === 'create' ? AuthenticatorAttestationResponse : AuthenticatorAssertionResponse),
      client: new TextDecoder().decode(r.clientDataJSON), sig: hex(r.signature), auth: hex(r.authenticatorData || (r.getAuthenticatorData && r.getAuthenticatorData())),
      handle: hex(r.userHandle), att: hex(r.attestationObject), transports: r.getTransports ? r.getTransports().join(',') : '',
      alg: r.getPublicKeyAlgorithm ? r.getPublicKeyAlgorithm() : 0,
      prf: x.prf && x.prf.results && x.prf.results.first instanceof ArrayBuffer ? hex(x.prf.results.first) : '',
      json: JSON.stringify(c.toJSON())};
  } catch (e) { return {ok: false, reads, name: e.name, message: e.message}; }
})`

type keysAnswer struct {
	OK         bool   `json:"ok"`
	Reads      int    `json:"reads"` // of the request's publicKey: 1 is the relay alone, more is Chrome too
	Own        bool   `json:"own"`
	ID         string `json:"id"`
	Raw        string `json:"raw"`
	RawBytes   []int  `json:"rawBytes"`
	Type       string `json:"type"`
	IsCred     bool   `json:"isCred"`
	IsResp     bool   `json:"isResp"`
	Client     string `json:"client"`
	Sig        string `json:"sig"`
	Auth       string `json:"auth"`
	Handle     string `json:"handle"`
	Att        string `json:"att"`
	Transports string `json:"transports"`
	Alg        int    `json:"alg"`
	PRF        string `json:"prf"`
	JSON       string `json:"json"`
	Name       string `json:"name"`
	Message    string `json:"message"`
}

// The page's WebAuthn calls reach a live view that says it can answer, the
// view's answer comes back as a credential the page can use, and with no
// such view the call is Chrome's own -- all while an agent's action holds
// the session, as a browser_wait does during a sign-in.
func TestKeysRelay(t *testing.T) {
	mgr := testChrome(t)
	mgr.cfg.KeysEverywhere = true
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s, viewURL := keysTestSession(t, ctx, mgr)
	virtualKey(t, ctx, mgr, s.meta.ID)

	// ask runs a request in the page, inside an action that holds the
	// session for as long as the request takes.
	ask := func(kind string, opts map[string]any) <-chan keysAnswer {
		out := make(chan keysAnswer, 1)
		go func() {
			var a keysAnswer
			err := mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
				o, _ := json.Marshal(opts)
				return evalJSON(ctx, tb, keysAskJS+"("+jsString(kind)+","+string(o)+")", &a)
			})
			if err != nil {
				a.Name, a.Message = "test", err.Error()
			}
			out <- a
		}()
		return out
	}
	wait := func(c <-chan keysAnswer) keysAnswer {
		t.Helper()
		select {
		case a := <-c:
			return a
		case <-time.After(20 * time.Second):
			t.Fatal("the page's request never settled")
			return keysAnswer{}
		}
	}

	// Nobody watching: Chrome answers, with its own (virtual) key.
	made := wait(ask("create", map[string]any{}))
	if !made.OK || made.Own || !made.IsCred || made.Att == "" {
		t.Fatalf("with no view, create should be Chrome's own: %+v", made)
	}
	// The wrapped functions look like the browser's.
	var looks struct {
		Get, Create string
		Len         int
		Binding     string
	}
	mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
		return evalJSON(ctx, tb, `({Get: navigator.credentials.get.toString(), Create: String(CredentialsContainer.prototype.create),
			Len: navigator.credentials.get.length, Binding: typeof window.`+keysBinding+` + '/' + typeof window.chromemcpKeysReply})`, &looks)
	})
	if looks.Get != "function get() { [native code] }" || looks.Create != "function create() { [native code] }" || looks.Len != 0 {
		t.Errorf("the wrapped functions: %+v", looks)
	}
	if looks.Binding != "undefined/undefined" {
		t.Errorf("the page can see the isolated world's functions: %s", looks.Binding)
	}

	dial := func(capable bool) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(viewURL, "http")+"/keys.ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		c.SetReadLimit(1 << 20)
		b, _ := json.Marshal(map[string]any{"t": "hello", "capable": capable})
		c.Write(ctx, websocket.MessageText, b)
		return c
	}
	type viewMsg struct {
		T       string `json:"t"`
		RID     string `json:"rid"`
		Kind    string `json:"kind"`
		Origin  string `json:"origin"`
		Msg     string `json:"msg"`
		Options struct {
			Challenge        string `json:"challenge"`
			RPID             string `json:"rpId"`
			Timeout          int    `json:"timeout"`
			AllowCredentials []struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			} `json:"allowCredentials"`
			Extensions struct {
				PRF struct {
					Eval struct {
						First string `json:"first"`
					} `json:"eval"`
				} `json:"prf"`
			} `json:"extensions"`
			RP struct {
				ID string `json:"id"`
			} `json:"rp"`
			User struct {
				ID string `json:"id"`
			} `json:"user"`
		} `json:"options"`
	}
	read := func(c *websocket.Conn, want string) viewMsg {
		t.Helper()
		rctx, rcancel := context.WithTimeout(ctx, 15*time.Second)
		defer rcancel()
		for {
			_, data, err := c.Read(rctx)
			if err != nil {
				t.Fatalf("waiting for %q from the server: %v", want, err)
			}
			var m viewMsg
			if json.Unmarshal(data, &m); m.T == want {
				return m
			}
		}
	}
	say := func(c *websocket.Conn, m map[string]any) {
		t.Helper()
		b, _ := json.Marshal(m)
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	joined := func(n int) {
		t.Helper()
		for i := 0; i < 100; i++ {
			able, unable := s.keyRelay.audience()
			if len(able)+len(unable) == n {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("the relay never had %d viewers", n)
	}

	// A view that cannot answer: told why, and Chrome answers.
	plain := dial(false)
	joined(1)
	got := ask("create", map[string]any{})
	if m := read(plain, "notice"); !strings.Contains(m.Msg, "not set up") {
		t.Errorf("the notice to a view that cannot answer: %q", m.Msg)
	}
	if a := wait(got); !a.OK || a.Own {
		t.Errorf("with only a view that cannot answer, create should be Chrome's own: %+v", a)
	}
	plain.Close(websocket.StatusNormalClosure, "")
	joined(0)

	// A view that said it can, whose browser then refuses to act for
	// another site from this origin: the policy without the switch, at a
	// page from before the view checked for that. The refusal is about the
	// view, not about the page's request, so Chrome answers the request
	// and the view is asked no more.
	half := dial(true)
	joined(1)
	got = ask("get", map[string]any{"allow": made.RawBytes})
	refusedAt := read(half, "request")
	say(half, map[string]any{"t": "error", "rid": refusedAt.RID, "name": "NotAllowedError",
		"message": "This origin is not permitted to use the 'remoteDesktopClientOverride' extension."})
	if a := wait(got); !a.OK || a.Own {
		t.Errorf("a view refused by its own browser should leave the request to Chrome: %+v", a)
	}
	if able, _ := s.keyRelay.audience(); len(able) != 0 || s.keyRelay.halfSet() != 1 {
		t.Errorf("that view should no longer count as able: %d able, %d half set", len(able), s.keyRelay.halfSet())
	}
	got = ask("get", map[string]any{"allow": made.RawBytes})
	if m := read(half, "notice"); !strings.Contains(m.Msg, "not set up") {
		t.Errorf("the notice to a view found unable: %q", m.Msg)
	}
	if a := wait(got); !a.OK || a.Own {
		t.Errorf("the next request should be Chrome's own: %+v", a)
	}
	half.Close(websocket.StatusNormalClosure, "")
	joined(0)

	// A view that can: it gets the request, in the JSON form its browser
	// parses, for the page's real origin; its answer is the page's.
	view := dial(true)
	defer view.CloseNow()
	joined(1)
	got = ask("get", map[string]any{"timeout": 60000})
	m := read(view, "request")
	if m.Kind != "get" || !strings.HasPrefix(m.Origin, "http://localhost:") || m.Options.RPID != "localhost" || m.Options.Timeout != 60000 {
		t.Errorf("the request the view got: %+v", m)
	}
	if m.Options.Challenge != "AQIDBAUGBwgJCgsMDQ4PEA" || len(m.Options.AllowCredentials) != 1 || m.Options.AllowCredentials[0].ID != "AQIDBAUGBwg" {
		t.Errorf("buffers should be base64url: %+v", m.Options)
	}
	if m.Options.Extensions.PRF.Eval.First != "HyA" { // the view's two bytes of the buffer, not all of it
		t.Errorf("a view of a buffer: %q", m.Options.Extensions.PRF.Eval.First)
	}
	cred := map[string]any{
		"id": "Y3JlZA", "rawId": "Y3JlZA", "type": "public-key", "authenticatorAttachment": "cross-platform",
		"response":               map[string]any{"clientDataJSON": "eyJ0eXBlIjoid2ViYXV0aG4uZ2V0In0", "authenticatorData": "AQID", "signature": "BAUG", "userHandle": "Bwg"},
		"clientExtensionResults": map[string]any{"prf": map[string]any{"results": map[string]any{"first": "CQo"}}},
	}
	say(view, map[string]any{"t": "result", "rid": m.RID, "credential": cred})
	a := wait(got)
	if !a.OK || !a.Own || !a.IsCred || !a.IsResp || a.ID != "Y3JlZA" || a.Raw != "99,114,101,100" || a.Type != "public-key" {
		t.Errorf("the credential the page got: %+v", a)
	}
	if a.Client != `{"type":"webauthn.get"}` || a.Auth != "1,2,3" || a.Sig != "4,5,6" || a.Handle != "7,8" || a.PRF != "9,10" {
		t.Errorf("the credential's buffers: %+v", a)
	}
	var back map[string]any
	if json.Unmarshal([]byte(a.JSON), &back); back["id"] != "Y3JlZA" {
		t.Errorf("toJSON: %s", a.JSON)
	}

	// Registering, the same way.
	got = ask("create", map[string]any{})
	m = read(view, "request")
	if m.Kind != "create" || m.Options.RP.ID != "localhost" || m.Options.User.ID != "AQIDBA" {
		t.Errorf("the create request the view got: %+v", m)
	}
	say(view, map[string]any{"t": "result", "rid": m.RID, "credential": map[string]any{
		"id": "bmV3", "rawId": "bmV3", "type": "public-key",
		"response": map[string]any{"clientDataJSON": "e30", "attestationObject": "AQI", "authenticatorData": "AwQ", "publicKey": "BQY",
			"publicKeyAlgorithm": -7, "transports": []string{"usb", "nfc"}},
		"clientExtensionResults": map[string]any{},
	}})
	if a := wait(got); !a.OK || !a.Own || !a.IsResp || a.Att != "1,2" || a.Auth != "3,4" || a.Transports != "usb,nfc" || a.Alg != -7 {
		t.Errorf("the registration the page got: %+v", a)
	}

	// The view's refusal is the page's error, by name.
	got = ask("get", map[string]any{})
	m = read(view, "request")
	say(view, map[string]any{"t": "error", "rid": m.RID, "name": "InvalidStateError", "message": "no"})
	if a := wait(got); a.OK || a.Name != "InvalidStateError" || a.Message != "no" {
		t.Errorf("an error from the view: %+v", a)
	}

	// "Leave it to the remote browser": Chrome answers, here with the key
	// that made the first credential.
	got = ask("get", map[string]any{"allow": made.RawBytes})
	m = read(view, "request")
	say(view, map[string]any{"t": "fallback", "rid": m.RID})
	if a := wait(got); !a.OK || a.Own || a.Raw != made.Raw || a.Sig == "" {
		t.Errorf("after the view passed it back, get should be Chrome's own: %+v", a)
	}

	// The page giving up withdraws the prompt.
	got = ask("get", map[string]any{"abortAfter": 300})
	m = read(view, "request")
	if c := read(view, "cancel"); c.RID != m.RID {
		t.Errorf("cancel for %q, want %q", c.RID, m.RID)
	}
	if a := wait(got); a.OK || a.Name != "AbortError" {
		t.Errorf("an aborted request: %+v", a)
	}

	// The passkey autofill is not a prompt: never sent to a view. (Chrome
	// refuses it here itself, having no field to fill.)
	before := s.keyRelay.next
	got = ask("get", map[string]any{"mediation": "conditional", "abortAfter": 300})
	if a := wait(got); a.OK || s.keyRelay.next != before {
		t.Errorf("a conditional request went to the view: %+v", a)
	}

	// A second view: both are asked, the first answer wins and the other
	// puts its prompt away. Then the views leave with a request open, and
	// it goes back to Chrome.
	other := dial(true)
	joined(2)
	got = ask("get", map[string]any{})
	m = read(view, "request")
	if m2 := read(other, "request"); m2.RID != m.RID {
		t.Errorf("the two views were asked about different requests: %q, %q", m.RID, m2.RID)
	}
	say(other, map[string]any{"t": "error", "rid": m.RID, "name": "NotAllowedError"})
	if c := read(view, "cancel"); c.RID != m.RID {
		t.Errorf("the view that did not answer was not told: %+v", c)
	}
	if a := wait(got); a.OK || a.Name != "NotAllowedError" {
		t.Errorf("the second view's answer: %+v", a)
	}
	got = ask("get", map[string]any{"allow": made.RawBytes})
	read(view, "request")
	other.Close(websocket.StatusNormalClosure, "")
	view.Close(websocket.StatusNormalClosure, "")
	if a := wait(got); !a.OK || a.Own {
		t.Errorf("after every view left, the open request should be Chrome's own: %+v", a)
	}
}

// A session nobody signs in through is left as it is, and one with passkeys
// disabled keeps them hidden.
func TestKeysOffByDefault(t *testing.T) {
	mgr := testChrome(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, _ := keysTestSession(t, ctx, mgr)
	var own bool
	err := mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
		return evalJSON(ctx, tb, `Object.getOwnPropertyNames(navigator.credentials.get).includes('toString')`, &own)
	})
	if err != nil || own {
		t.Errorf("an anonymous headless session has the shim: %v %v", own, err)
	}
}

// The whole road, with a real browser at the view: a second Chrome, allowed
// by policy to act for another site as a remote desktop client, opens the
// session's live view; the session's page asks for a key; the person clicks
// "Use this computer"; that Chrome's key (a virtual one) answers; and the
// page gets a credential made out to the page's own origin.
//
// It needs what README.md's setup gives a person's Chrome: the policy
// WebAuthenticationRemoteProxiedRequestsAllowed on this machine. Without it
// the view says it cannot answer, and the test is skipped.
func TestKeysViewer(t *testing.T) {
	mgr := testChrome(t)
	mgr.cfg.KeysEverywhere = true
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s, viewURL := keysTestSession(t, ctx, mgr)
	keysViewer(t, ctx, mgr, s, viewURL, "/cast")
}

// The same through noVNC's own page, on a headful session: the one a
// sign-in is usually done in, and passed keys without being asked to
// (keysOn). It needs what TestPasteViewerNoVNC needs.
func TestKeysViewerNoVNC(t *testing.T) {
	novnc := os.Getenv("CHROMEMCP_TEST_NOVNC")
	xvnc := defaultXvnc()
	if novnc == "" || xvnc == "" {
		t.Skip("CHROMEMCP_TEST_NOVNC and an Xvnc are needed")
	}
	mgr := testChrome(t)
	mgr.cfg.Xvnc = xvnc
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s, viewURL := keysTestSession(t, ctx, mgr, modeHeadful, novnc)
	keysViewer(t, ctx, mgr, s, viewURL, "/vnc.html?autoconnect=1&resize=scale&path=ws")
}

// Half of README.md's setup: the policy, without the switch Chrome needs
// before 160 (or, from 160, without this origin in the list). The browser
// then reads a request to act for another site and refuses it. On
// 2026-12-18 the view offered "Use this computer" all the same, and the
// refusal went to Google's sign-in page as the answer to its passkey request.
//
// The view has to find this out by itself before any request: say what is
// missing, and take none. And where it cannot find out (no conditional
// requests to probe with), the refusal of a real request must become "leave
// it to the remote browser", never the page's failure.
func TestKeysViewerHalfSet(t *testing.T) {
	mgr := testChrome(t)
	mgr.cfg.KeysEverywhere = true
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s, viewURL := keysTestSession(t, ctx, mgr)
	origin := viewURL[:strings.Index(viewURL, "/view/")]

	// The session's Chrome has no key here, so a request that becomes its
	// own waits until the page gives up on it. (A virtual key would answer,
	// but the screencast is a second DevTools client on the tab, and
	// Chrome drops a tab's virtual keys when one of those detaches.) That
	// Chrome took the request shows in who read it: handed is true when
	// Chrome did, after the relay.
	handed := func(a keysAnswer) bool { return !a.OK && !a.Own && a.Name == "AbortError" && a.Reads >= 2 }
	ask := func() <-chan keysAnswer {
		out := make(chan keysAnswer, 1)
		go func() {
			var a keysAnswer
			err := mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
				return evalJSON(ctx, tb, keysAskJS+`("get", {abortAfter: 1500})`, &a)
			})
			if err != nil {
				a.Name, a.Message = "test", err.Error()
			}
			out <- a
		}()
		return out
	}
	wait := func(c <-chan keysAnswer) keysAnswer {
		t.Helper()
		select {
		case a := <-c:
			return a
		case <-time.After(20 * time.Second):
			t.Fatal("the page's request never settled")
			return keysAnswer{}
		}
	}
	// open starts a viewer Chrome (no switch) at the view, after running
	// before in each of its documents, and returns once the view has said
	// what it can do.
	open := func(before string) *session {
		t.Helper()
		viewer, err := mgr.start(ctx, startOptions{Device: nativeDevice})
		if err != nil {
			t.Fatal(err)
		}
		err = mgr.withTab(ctx, viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
			if before != "" {
				err := chromedp.Run(tb.ctx, chromedp.ActionFunc(func(ctx context.Context) error {
					_, err := page.AddScriptToEvaluateOnNewDocument(before).Do(ctx)
					return err
				}))
				if err != nil {
					return err
				}
			}
			return navigate(ctx, tb, viewURL+"/cast", 20*time.Second)
		})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 250; i++ {
			if able, unable := s.keyRelay.audience(); len(able)+len(unable) > 0 {
				return viewer
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("the view never connected for security keys")
		return nil
	}
	notice := func(viewer *session) string {
		t.Helper()
		var text string
		for i := 0; i < 100 && text == ""; i++ {
			mgr.withTab(ctx, viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
				return evalJSON(ctx, tb, `(document.getElementById('chromemcp-keys-setup') || {textContent: ''}).textContent`, &text)
			})
			if text == "" {
				time.Sleep(50 * time.Millisecond)
			}
		}
		return text
	}
	prompted := func(viewer *session) bool {
		var there bool
		mgr.withTab(ctx, viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
			return evalJSON(ctx, tb, `!!document.getElementById('chromemcp-keys')`, &there)
		})
		return there
	}

	// The view finds out by itself.
	viewer := open("")
	if able, _ := s.keyRelay.audience(); len(able) != 0 {
		t.Fatal("a browser that was never given this origin says it can pass keys")
	}
	if s.keyRelay.halfSet() == 0 {
		t.Skip("this machine's Chrome has no policy for passing keys at all (WebAuthenticationRemoteProxiedRequestsAllowed); see README.md")
	}
	if text := notice(viewer); !strings.Contains(text, "will not pass") || !strings.Contains(text, origin) {
		t.Errorf("the view should say what is missing, with its origin %s: %q", origin, text)
	}
	got := ask()
	if a := wait(got); !handed(a) {
		t.Errorf("with the setup half done, the request should be the remote browser's own: %+v", a)
	}
	if prompted(viewer) {
		t.Error("the view offered to use this computer")
	}
	if err := mgr.remove(viewer.meta.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 250; i++ {
		if able, unable := s.keyRelay.audience(); len(able)+len(unable) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// A view that cannot find out beforehand: it offers, is refused by its
	// own browser when asked, and hands the request back.
	viewer = open(`PublicKeyCredential.isConditionalMediationAvailable = undefined;`)
	if able, _ := s.keyRelay.audience(); len(able) != 1 {
		t.Fatalf("without its second check the view should take requests: %d able", len(able))
	}
	got = ask()
	err := mgr.withTab(ctx, viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
		cctx, cancel := context.WithTimeout(tb.ctx, 15*time.Second)
		defer cancel()
		return chromedp.Run(cctx,
			chromedp.WaitVisible(`#chromemcp-keys`, chromedp.ByQuery),
			chromedp.Click(`//*[@id="chromemcp-keys"]//button[contains(., "Use this computer")]`, chromedp.BySearch))
	})
	if err != nil {
		t.Fatalf("the view's prompt: %v", err)
	}
	if a := wait(got); !handed(a) {
		t.Errorf("refused by the viewer's browser, the request should be the remote browser's own: %+v", a)
	}
	if text := notice(viewer); !strings.Contains(text, "will not pass") {
		t.Errorf("after the refusal the view should say what is missing: %q", text)
	}
	if able, _ := s.keyRelay.audience(); len(able) != 0 || s.keyRelay.halfSet() != 1 {
		t.Errorf("after the refusal the view should take no more: %d able, %d half set", len(able), s.keyRelay.halfSet())
	}
}

func keysViewer(t *testing.T, ctx context.Context, mgr *manager, s *session, viewURL, page string) {
	t.Helper()

	// The viewer's Chrome is told the view's origin may ask for others.
	origin := viewURL[:strings.Index(viewURL, "/view/")]
	mgr.cfg.ChromeFlags = append(mgr.cfg.ChromeFlags, "--webauthn-remote-proxied-requests-allowed-additional-origin="+origin)
	viewer, err := mgr.start(ctx, startOptions{Device: nativeDevice})
	if err != nil {
		t.Fatal(err)
	}
	virtualKey(t, ctx, mgr, viewer.meta.ID)
	err = mgr.withTab(ctx, viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
		return navigate(ctx, tb, viewURL+page, 20*time.Second)
	})
	if err != nil {
		t.Fatal(err)
	}
	var able, unable []*keyViewer
	for i := 0; i < 250 && len(able)+len(unable) == 0; i++ {
		time.Sleep(20 * time.Millisecond)
		able, unable = s.keyRelay.audience()
	}
	if len(able) == 0 {
		if len(unable) == 0 {
			t.Fatal("the view never connected for security keys")
		}
		t.Skip("this machine's Chrome may not act as a remote desktop client (policy WebAuthenticationRemoteProxiedRequestsAllowed); see README.md")
	}

	ask := func(kind string, opts map[string]any) <-chan keysAnswer {
		out := make(chan keysAnswer, 1)
		go func() {
			var a keysAnswer
			err := mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
				o, _ := json.Marshal(opts)
				return evalJSON(ctx, tb, keysAskJS+"("+jsString(kind)+","+string(o)+")", &a)
			})
			if err != nil {
				a.Name, a.Message = "test", err.Error()
			}
			out <- a
		}()
		return out
	}
	// press waits for the view's prompt and clicks the button with the label.
	press := func(label string) string {
		t.Helper()
		var text string
		err := mgr.withTab(ctx, viewer.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
			cctx, cancel := context.WithTimeout(tb.ctx, 15*time.Second)
			defer cancel()
			sel := `//*[@id="chromemcp-keys"]//button[contains(., ` + jsString(label) + `)]`
			return chromedp.Run(cctx,
				chromedp.WaitVisible(`#chromemcp-keys`, chromedp.ByQuery),
				chromedp.Text(`#chromemcp-keys`, &text, chromedp.ByQuery),
				chromedp.Click(sel, chromedp.BySearch))
		})
		if err != nil {
			t.Fatalf("the view's prompt (%s): %v", label, err)
		}
		return text
	}
	wait := func(c <-chan keysAnswer) keysAnswer {
		t.Helper()
		select {
		case a := <-c:
			return a
		case <-time.After(20 * time.Second):
			t.Fatal("the page's request never settled")
			return keysAnswer{}
		}
	}
	pageOrigin := ""
	mgr.withTab(ctx, s.meta.ID, "", func(ctx context.Context, _ *session, tb *tab) error {
		return evalJSON(ctx, tb, `location.origin`, &pageOrigin)
	})

	got := ask("create", map[string]any{})
	if text := press("Use this computer"); !strings.Contains(text, "localhost") || !strings.Contains(text, pageOrigin) {
		t.Errorf("the prompt should name the site and the page: %q", text)
	}
	made := wait(got)
	if !made.OK || !made.Own || made.Att == "" || len(made.RawBytes) == 0 {
		t.Fatalf("registering through the view: %+v", made)
	}
	var client struct{ Type, Origin, Challenge string }
	json.Unmarshal([]byte(made.Client), &client)
	if client.Type != "webauthn.create" || client.Origin != pageOrigin || client.Challenge != "AQIDBAUGBwgJCgsMDQ4PEA" {
		t.Errorf("the credential should be made out to the page %s: %s", pageOrigin, made.Client)
	}

	got = ask("get", map[string]any{"allow": made.RawBytes})
	press("Use this computer")
	a := wait(got)
	json.Unmarshal([]byte(a.Client), &client)
	if !a.OK || !a.Own || a.Raw != made.Raw || a.Sig == "" || client.Type != "webauthn.get" || client.Origin != pageOrigin {
		t.Errorf("signing in through the view: %+v", a)
	}

	// The other two buttons.
	got = ask("get", map[string]any{"allow": made.RawBytes})
	press("Cancel")
	if a := wait(got); a.OK || a.Name != "NotAllowedError" {
		t.Errorf("Cancel at the view: %+v", a)
	}
	// The session's Chrome has no key of its own here, so its answer is to
	// wait; the page gives up on it.
	got = ask("get", map[string]any{"allow": made.RawBytes, "abortAfter": 1500})
	press("Leave it to the remote browser")
	if a := wait(got); a.OK || a.Own || a.Name != "AbortError" {
		t.Errorf("left to the remote browser: %+v", a)
	}
}
