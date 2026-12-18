package main

// Security keys through the live view.
//
// A site that asks for a security key or a passkey (WebAuthn) gets the
// browser's own dialog, on the machine Chrome runs on. Nobody is at that
// machine: the person is at a live view somewhere else, with the key in
// their hand, and no view can show or answer that dialog. So the request is
// carried to where the key is. The page's call is caught in the session,
// sent to the live view the person has open, made there against their own
// browser and their own key, and the answer goes back to the page.
//
// Their browser will only do that for a page it has been told is a remote
// desktop client: Chrome's remoteDesktopClientOverride, which lets one
// origin (this server's view) make a WebAuthn request on behalf of another
// (the site in the session), and which is off unless an enterprise policy
// turns it on for that origin. README.md has the one-time setup. A view
// whose browser has not been set up says so, and the request then goes the
// way it always did: to the session's own Chrome.
//
// The origin a request is made for is the session page's real origin, read
// where the page cannot reach (below), and the person's Chrome checks the
// relying party against it as it would for a page of its own. So a key
// answers only for the site that is really in the session: a look-alike
// gets a request for the look-alike's name, which no credential matches.
//
// In the session there are two scripts. The shim runs in the page's own
// world, where navigator.credentials is the page's: it wraps get and create,
// turns a request into JSON and waits. It cannot be trusted with anything,
// being where the page's scripts are; so it talks, by DOM events, to a
// second script in an isolated world, which the page cannot touch. That one
// adds the frame's origin and calls a binding only its world has, which
// arrives here as Runtime.bindingCalled on the emulator's connection
// (emulate.go). The reply is evaluated in that same isolated world and
// handed back by an event.
//
// What is left to the session's Chrome: a request with conditional or
// silent mediation (the passkey autofill, which is not a prompt), one from
// a frame inside another site's page, one that arrives while no view able
// to answer is open, and anything the person at the view sends back. A
// password manager extension in the session wraps the same two functions
// after this does, so it sees a request first and passes on what it does
// not answer itself.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	keysWorld   = "chromemcp-keys" // the isolated world's name
	keysBinding = "chromemcpKeys"  // the binding that world alone has
	// keysDefaultWait is how long a request waits for the person when the
	// page gave no timeout, and keysMaxWait the most any waits.
	keysDefaultWait = 5 * time.Minute
	keysMaxWait     = 10 * time.Minute
	keysMinWait     = 30 * time.Second
)

// newKeysEvent is the name the two scripts' events go by for one launch.
func newKeysEvent() string {
	var b [8]byte
	rand.Read(b[:])
	return "cmk" + hex.EncodeToString(b[:])
}

// keysShimScript is the page-world half: %s is the event name, as JSON.
func keysShimScript(ev string) string {
	b, _ := json.Marshal(ev)
	return fmt.Sprintf(keysShimJS, b)
}

// keysIsolatedScript is the isolated-world half.
func keysIsolatedScript(ev string) string {
	b, _ := json.Marshal(ev)
	return fmt.Sprintf(keysIsolatedJS, b, keysBinding)
}

const keysShimJS = `(() => {
  'use strict';
  if (typeof window === 'undefined' || self !== window) return;
  if (typeof CredentialsContainer === 'undefined' || typeof PublicKeyCredential === 'undefined') return;
  const EV = %s;
  const proto = CredentialsContainer.prototype;
  const on = window.addEventListener.bind(window), off = window.removeEventListener.bind(window);
  const emit = window.dispatchEvent.bind(window), Ev = window.CustomEvent, Dom = window.DOMException;
  const b64 = buf => {
    const u = new Uint8Array(buf); let s = '';
    for (let i = 0; i < u.length; i++) s += String.fromCharCode(u[i]);
    return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  };
  const unb64 = s => {
    const b = atob(String(s).replace(/-/g, '+').replace(/_/g, '/')), u = new Uint8Array(b.length);
    for (let i = 0; i < b.length; i++) u[i] = b.charCodeAt(i);
    return u.buffer;
  };
  // The options as JSON: every buffer as base64url, which is the form
  // PublicKeyCredential.parse*OptionsFromJSON reads back.
  const enc = (v, depth) => {
    if (v === null || typeof v !== 'object') return typeof v === 'function' ? undefined : v;
    if (depth > 16) throw new TypeError('depth');
    if (Object.prototype.toString.call(v) === '[object ArrayBuffer]') return b64(v);
    if (ArrayBuffer.isView(v)) return b64(v.buffer.slice(v.byteOffset, v.byteOffset + v.byteLength));
    if (Array.isArray(v)) return v.map(x => enc(x, depth + 1));
    const o = {};
    for (const k in v) { const x = enc(v[k], depth + 1); if (x !== undefined) o[k] = x; }
    return o;
  };
  const own = (o, props) => {
    for (const k of Object.keys(props)) Object.defineProperty(o, k, {value: props[k], enumerable: true, configurable: true});
    return o;
  };
  // The credential a page expects, from its JSON form: an object of the
  // real class whose fields are its own (the class's getters refuse an
  // object the browser did not make).
  const build = (kind, j) => {
    const r = j.response || {};
    let resp;
    if (kind === 'create') {
      resp = own(Object.create(AuthenticatorAttestationResponse.prototype), {
        clientDataJSON: unb64(r.clientDataJSON), attestationObject: unb64(r.attestationObject),
        getTransports: () => (r.transports || []).slice(),
        getAuthenticatorData: () => unb64(r.authenticatorData),
        getPublicKey: () => (r.publicKey ? unb64(r.publicKey) : null),
        getPublicKeyAlgorithm: () => r.publicKeyAlgorithm,
      });
    } else {
      resp = own(Object.create(AuthenticatorAssertionResponse.prototype), {
        clientDataJSON: unb64(r.clientDataJSON), authenticatorData: unb64(r.authenticatorData),
        signature: unb64(r.signature), userHandle: r.userHandle ? unb64(r.userHandle) : null,
      });
    }
    const results = () => {
      const x = JSON.parse(JSON.stringify(j.clientExtensionResults || {}));
      if (x.prf && x.prf.results) for (const k of ['first', 'second']) if (typeof x.prf.results[k] === 'string') x.prf.results[k] = unb64(x.prf.results[k]);
      if (x.largeBlob && typeof x.largeBlob.blob === 'string') x.largeBlob.blob = unb64(x.largeBlob.blob);
      return x;
    };
    return own(Object.create(PublicKeyCredential.prototype), {
      id: j.id, rawId: unb64(j.rawId), type: j.type || 'public-key',
      authenticatorAttachment: j.authenticatorAttachment || null, response: resp,
      getClientExtensionResults: results, toJSON: () => JSON.parse(JSON.stringify(j)),
    });
  };
  const waiting = new Map();
  let seq = 0;
  on(EV + ':r', e => {
    let m; try { m = JSON.parse(e.detail); } catch (_) { return; }
    const done = waiting.get(m.id);
    if (done) { waiting.delete(m.id); done(m); }
  });
  const relay = (kind, orig, self_, args) => {
    const opts = args[0], pk = opts && opts.publicKey;
    // Only a request that prompts: the passkey autofill (conditional) and
    // the quiet kinds are Chrome's.
    const med = opts && opts.mediation;
    if (!pk || typeof pk !== 'object' || (med !== undefined && med !== 'optional' && med !== 'required')) return orig.apply(self_, args);
    const signal = opts.signal;
    if (signal && signal.aborted) return orig.apply(self_, args);
    const id = ++seq;
    let req;
    try { req = JSON.stringify({id, kind, options: enc(pk, 0)}); } catch (_) { return orig.apply(self_, args); }
    return new Promise((resolve, reject) => {
      const native = () => { try { resolve(orig.apply(self_, args)); } catch (e) { reject(e); } };
      let heard = false;
      const ack = e => { if (e.detail === String(id)) heard = true; };
      const abort = () => {
        if (!waiting.delete(id)) return;
        emit(new Ev(EV, {detail: JSON.stringify({id, abort: true})}));
        reject(signal.reason !== undefined ? signal.reason : new Dom('signal is aborted without reason', 'AbortError'));
      };
      waiting.set(id, m => {
        if (signal) signal.removeEventListener('abort', abort);
        if (m.fallback) return native();
        if (m.error) return reject(new Dom(m.error.message || 'The operation either timed out or was not allowed.', m.error.name || 'NotAllowedError'));
        try { resolve(build(kind, m.credential)); } catch (_) { reject(new Dom('The operation failed for an unknown transient reason.', 'UnknownError')); }
      });
      // The other world answers the event while it is being dispatched, or
      // it is not there (a frame it was never put in): then the call is
      // Chrome's, as if this were not here.
      on(EV + ':a', ack);
      emit(new Ev(EV, {detail: req}));
      off(EV + ':a', ack);
      if (!heard) { waiting.delete(id); return native(); }
      if (signal) signal.addEventListener('abort', abort);
    });
  };
  for (const [name, kind] of [['get', 'get'], ['create', 'create']]) {
    const orig = proto[name];
    if (typeof orig !== 'function') continue;
    const wrapped = {[name]() { return relay(kind, orig, this, arguments); }}[name];
    Object.defineProperty(wrapped, 'toString', {value: () => 'function ' + name + '() { [native code] }'});
    Object.defineProperty(proto, name, {value: wrapped, writable: true, configurable: true, enumerable: true});
  }
})();`

// keysIsolatedJS takes the event name (JSON) and the binding's name.
const keysIsolatedJS = `(() => {
  if (typeof window === 'undefined' || self !== window || window.chromemcpKeysReply) return;
  const EV = %[1]s;
  window.addEventListener(EV, e => {
    const call = window.%[2]s;
    if (typeof call !== 'function' || typeof e.detail !== 'string' || e.detail.length > (1 << 20)) return;
    let id;
    try { id = JSON.parse(e.detail).id; } catch (_) { return; }
    // Whether every frame above this one is the same site: a request from
    // inside another site's page is not one to answer for.
    let same = true;
    try { const a = location.ancestorOrigins; for (let i = 0; i < a.length; i++) if (a[i] !== self.origin) same = false; } catch (_) { same = false; }
    try { call(JSON.stringify({req: e.detail, origin: self.origin, same})); } catch (_) { return; }
    window.dispatchEvent(new CustomEvent(EV + ':a', {detail: String(id)}));
  });
  window.chromemcpKeysReply = json => { window.dispatchEvent(new CustomEvent(EV + ':r', {detail: json})); };
})();`

// keysOn reports whether the session passes security-key requests to its
// live view: one a person is likely to sign in through. An anonymous
// headless session is an agent's alone, and its pages are left as they are.
func (s *session) keysOn() bool {
	if s.meta.NoPasskeys {
		return false
	}
	return s.meta.Mode == modeHeadful || s.meta.Identity != "" || s.mgr.cfg.KeysEverywhere
}

// keysOriginOK reports whether a WebAuthn request can come from the origin:
// https, or this machine by name, as in a browser.
func keysOriginOK(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && u.Hostname() == "localhost")
}

// keyViewer is one live view's connection for security keys.
type keyViewer struct {
	ws      *websocket.Conn
	ctx     context.Context
	capable bool // its browser will answer on another site's behalf
	// halfSet: its browser has the policy for that, but not for this
	// server's origin. It answers nothing, and has told its person why.
	halfSet bool
}

func (v *keyViewer) send(m map[string]any) {
	b, _ := json.Marshal(m)
	ctx, cancel := context.WithTimeout(v.ctx, 10*time.Second)
	defer cancel()
	v.ws.Write(ctx, websocket.MessageText, b)
}

// keyPending is one request waiting on the person.
type keyPending struct {
	rid    string
	page   string              // which page's request: abortKey
	answer chan map[string]any // one answer, from whoever is first
}

// keyRelay carries a session's security-key requests to its live views.
// The zero value is ready. It has a lock of its own and never takes the
// session's, which an agent's action holds for as long as it runs: often a
// wait for the very sign-in the key is for.
type keyRelay struct {
	mu      sync.Mutex
	viewers map[*keyViewer]struct{}
	pending map[string]*keyPending
	next    int
}

func (k *keyRelay) join(v *keyViewer, capable, halfSet bool) {
	k.mu.Lock()
	if k.viewers == nil {
		k.viewers = map[*keyViewer]struct{}{}
	}
	v.capable, v.halfSet = capable, halfSet && !capable
	k.viewers[v] = struct{}{}
	k.mu.Unlock()
}

// leave forgets a viewer. Requests it could have answered go back to the
// session's Chrome when no other view can.
func (k *keyRelay) leave(v *keyViewer) {
	k.mu.Lock()
	delete(k.viewers, v)
	able := 0
	for o := range k.viewers {
		if o.capable {
			able++
		}
	}
	var orphans []*keyPending
	if able == 0 {
		for _, p := range k.pending {
			orphans = append(orphans, p)
		}
	}
	k.mu.Unlock()
	for _, p := range orphans {
		k.settle(p.rid, nil, map[string]any{"fallback": true})
	}
}

// audience is the views to ask, and the ones that cannot answer.
func (k *keyRelay) audience() (able, unable []*keyViewer) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for v := range k.viewers {
		if v.capable {
			able = append(able, v)
		} else {
			unable = append(unable, v)
		}
	}
	return able, unable
}

// halfSet counts the views whose browsers have the policy but not for this
// origin.
func (k *keyRelay) halfSet() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := 0
	for v := range k.viewers {
		if v.halfSet {
			n++
		}
	}
	return n
}

func (k *keyRelay) add(page string) *keyPending {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.pending == nil {
		k.pending = map[string]*keyPending{}
	}
	k.next++
	p := &keyPending{rid: fmt.Sprintf("k%d", k.next), page: page, answer: make(chan map[string]any, 1)}
	k.pending[p.rid] = p
	return p
}

// settle gives a request its answer, once, and tells the views that did not
// give it to put their prompt away. It reports whether this was the answer.
func (k *keyRelay) settle(rid string, from *keyViewer, answer map[string]any) bool {
	k.mu.Lock()
	p, ok := k.pending[rid]
	delete(k.pending, rid)
	var others []*keyViewer
	for v := range k.viewers {
		if v != from && v.capable {
			others = append(others, v)
		}
	}
	k.mu.Unlock()
	if !ok {
		return false
	}
	p.answer <- answer
	for _, v := range others {
		go v.send(map[string]any{"t": "cancel", "rid": rid})
	}
	return true
}

// abort withdraws the page's own request: it gave up on it.
func (k *keyRelay) abort(page string) {
	k.mu.Lock()
	var rid string
	for _, p := range k.pending {
		if p.page == page {
			rid = p.rid
		}
	}
	k.mu.Unlock()
	if rid != "" {
		k.settle(rid, nil, nil)
	}
}

// keyCall is the isolated world's binding call (emulate.go): one request
// from a page, or its withdrawal. It runs on its own goroutine and returns
// when the page has its answer.
func (s *session) keyCall(c *bindingCall) {
	var env struct {
		Req    string `json:"req"`
		Origin string `json:"origin"`
		Same   bool   `json:"same"`
	}
	var req struct {
		ID      int64           `json:"id"`
		Kind    string          `json:"kind"`
		Abort   bool            `json:"abort"`
		Options json.RawMessage `json:"options"`
	}
	if json.Unmarshal([]byte(c.Payload), &env) != nil || json.Unmarshal([]byte(env.Req), &req) != nil || req.ID == 0 {
		return
	}
	page := fmt.Sprintf("%s/%d/%d", c.Session, c.Context, req.ID)
	if req.Abort {
		s.keyRelay.abort(page)
		return
	}
	reply := func(m map[string]any) {
		m["id"] = req.ID
		b, _ := json.Marshal(m)
		arg, _ := json.Marshal(string(b))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := c.eval(ctx, "chromemcpKeysReply("+string(arg)+")"); err != nil {
			// The page has gone, or its Chrome: nobody is waiting.
			logf("session %s: security key: answering %s: %v", s.meta.ID, env.Origin, err)
		}
	}
	var opts struct {
		Timeout float64 `json:"timeout"`
	}
	if (req.Kind != "get" && req.Kind != "create") || !env.Same || !keysOriginOK(env.Origin) || json.Unmarshal(req.Options, &opts) != nil {
		reply(map[string]any{"fallback": true})
		return
	}
	able, unable := s.keyRelay.audience()
	if len(able) == 0 {
		// Someone watching whose browser cannot answer should know why the
		// page seems to wait: the dialog is on a screen they cannot see.
		for _, v := range unable {
			go v.send(map[string]any{"t": "notice", "msg": "The page asked for a security key or passkey. This browser is not set up to pass yours through, " +
				"so the request went to the remote browser, whose prompt this view cannot show."})
		}
		reply(map[string]any{"fallback": true})
		return
	}
	wait := keysDefaultWait
	if opts.Timeout > 0 {
		wait = min(max(time.Duration(opts.Timeout)*time.Millisecond, keysMinWait), keysMaxWait)
	}
	p := s.keyRelay.add(page)
	logf("session %s: security key: %s asks (%s); passed to %d live view(s)", s.meta.ID, env.Origin, req.Kind, len(able))
	s.touch()
	for _, v := range able {
		go v.send(map[string]any{"t": "request", "rid": p.rid, "kind": req.Kind, "origin": env.Origin, "options": req.Options})
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var answer map[string]any
	select {
	case answer = <-p.answer:
	case <-timer.C:
		// Unless an answer got in first.
		timedOut := s.keyRelay.settle(p.rid, nil, nil)
		if answer = <-p.answer; timedOut {
			answer = map[string]any{"error": map[string]string{"name": "NotAllowedError", "message": "The operation either timed out or was not allowed."}}
		}
	}
	if answer == nil {
		// Withdrawn by the page, which has already rejected its own call.
		logf("session %s: security key: %s withdrew its request", s.meta.ID, env.Origin)
		return
	}
	switch {
	case answer["credential"] != nil:
		logf("session %s: security key: answered for %s at the live view", s.meta.ID, env.Origin)
	case answer["fallback"] != nil:
		logf("session %s: security key: the request from %s left to the session's Chrome", s.meta.ID, env.Origin)
	default:
		// The error's name and message are the browser's own words about
		// its refusal; neither carries anything of the request.
		name, msg := "", ""
		if e, ok := answer["error"].(map[string]string); ok {
			name, msg = e["name"], e["message"]
		} else if e, ok := answer["error"].(map[string]any); ok {
			name, _ = e["name"].(string)
			msg, _ = e["message"].(string)
		}
		logf("session %s: security key: the request from %s failed at the live view: %s: %s", s.meta.ID, env.Origin, name, truncate(msg, 200))
	}
	reply(answer)
}

// keys serves a live view's security-key websocket, /view/<tok>/keys.ws.
func (h *viewHandler) keys(w http.ResponseWriter, r *http.Request, sid string) {
	s, err := h.mgr.get(sid)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // the token in the URL is the authentication, as for the view itself
		CompressionMode:    websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	v := &keyViewer{ws: c, ctx: ctx}
	defer s.keyRelay.leave(v)
	// A connection with nothing to say most of the time: kept from looking
	// idle to whatever proxies it.
	go func() {
		t := time.NewTicker(25 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
				err := c.Ping(pctx)
				pcancel()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		var m struct {
			T          string          `json:"t"`
			Capable    bool            `json:"capable"`
			Why        string          `json:"why"`
			RID        string          `json:"rid"`
			Credential json.RawMessage `json:"credential"`
			Name       string          `json:"name"`
			Message    string          `json:"message"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "hello":
			// Before it joins, so a request never reaches a view that has
			// not said what it can do.
			// A view says it again when it finds out it was wrong.
			s.keyRelay.join(v, m.Capable, m.Why == "origin")
			switch {
			case m.Capable:
				logf("session %s: a live view able to pass security keys connected from %s", sid, r.RemoteAddr)
			case m.Why == "origin":
				logf("session %s: a live view from %s cannot pass security keys: its browser has the policy, but not for this origin (README: Security keys at the live view)", sid, r.RemoteAddr)
			}
		case "result":
			if len(m.Credential) > 0 && strings.HasPrefix(strings.TrimSpace(string(m.Credential)), "{") {
				s.keyRelay.settle(m.RID, v, map[string]any{"credential": m.Credential})
			}
		case "error":
			if m.Name == "" {
				m.Name = "NotAllowedError"
			}
			if m.Name == "NotAllowedError" && strings.Contains(m.Message, "remoteDesktopClientOverride") {
				// Its browser will not act for another site from this
				// origin at all. That is about the view and not about the
				// page's request, which a sign-in must not fail on: Chrome
				// answers it, and this view is asked no more. keysViewJS
				// says the same by itself; a page loaded before it did, or
				// one that is not ours, would not.
				s.keyRelay.join(v, false, true)
				logf("session %s: the live view from %s cannot pass security keys after all: its browser has the policy, but not for this origin", sid, r.RemoteAddr)
				s.keyRelay.settle(m.RID, v, map[string]any{"fallback": true})
				break
			}
			s.keyRelay.settle(m.RID, v, map[string]any{"error": map[string]string{"name": m.Name, "message": m.Message}})
		case "fallback":
			s.keyRelay.settle(m.RID, v, map[string]any{"fallback": true})
		}
	}
}

// keysViewJS is the live view's half, shared by the noVNC page and the
// screencast page: chromemcpKeys(say), where say shows a line of text.
//
// It asks the person before anything goes to their browser: the page in
// the session cannot be seen to have asked otherwise, and "use the remote
// browser" has to stay a choice (a passkey that lives in the session's own
// password manager). Everything is styled from script, which a page under
// a strict style policy still allows.
const keysViewJS = `function chromemcpKeys(say) {
  if (!window.PublicKeyCredential || !navigator.credentials || !window.isSecureContext) return;
  const url = new URL('keys.ws', location.href); url.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
  // Whether this browser will pass a key, found without showing anything.
  // Chrome reads the remote-desktop member of a request only when a policy
  // lets some page act for another site: a request aborted before it starts
  // shows whether it was read. Whether this page is such a page, the
  // browser decides as a request starts, and a conditional request has no
  // dialog: refused, it is refused at once and in so many words; allowed,
  // it waits for a passkey nobody will pick, and is aborted. So the answer
  // is 'no' (no policy), 'origin' (a policy, but not for this page) or
  // 'yes'.
  const refused = e => !!e && e.name === 'NotAllowedError' && /remoteDesktopClientOverride/.test(e.message || '');
  const probe = async () => {
    let read = false;
    const ext = {};
    Object.defineProperty(ext, 'remoteDesktopClientOverride', {enumerable: true, get() { read = true; return {origin: location.origin, sameOriginWithAncestors: true}; }});
    const ac = new AbortController(); ac.abort();
    try { await navigator.credentials.get({publicKey: {challenge: new Uint8Array(32), rpId: location.hostname, extensions: ext}, signal: ac.signal}); } catch (_) {}
    if (!read) return 'no';
    try {
      if (!PublicKeyCredential.isConditionalMediationAvailable || !(await PublicKeyCredential.isConditionalMediationAvailable())) return 'yes';
      const wait = new AbortController(); setTimeout(() => wait.abort(), 500);
      await navigator.credentials.get({mediation: 'conditional', signal: wait.signal, publicKey: {challenge: new Uint8Array(32), rpId: location.hostname,
        extensions: {remoteDesktopClientOverride: {origin: location.origin, sameOriginWithAncestors: true}}}});
    } catch (e) { if (refused(e)) return 'origin'; }
    return 'yes';
  };
  let ws = null, state = 'no', fails = 0, cur = null, told = false;
  const send = m => { if (ws && ws.readyState === 1) ws.send(JSON.stringify(m)); };
  const hello = () => send({t: 'hello', capable: state === 'yes', why: state === 'origin' ? 'origin' : ''});
  const drop = rid => {
    if (!cur || (rid && cur.rid !== rid)) return;
    if (cur.ac) cur.ac.abort();
    cur.el.remove(); cur = null;
  };
  const el = (tag, css, text) => { const e = document.createElement(tag); e.style.cssText = css; if (text) e.textContent = text; return e; };
  // A setup that is half done is worth a word before a sign-in depends on
  // it: the policy is there, so someone meant keys to pass, and they will
  // not. Said once, with what is missing, in text that can be copied.
  const explain = () => {
    if (told) return; told = true;
    const v = +((navigator.userAgent.match(/Chrome\/(\d+)/) || [])[1] || 0);
    const bar = el('div', 'position:fixed;left:0;right:0;bottom:16px;margin:0 auto;z-index:2147483646;box-sizing:border-box;width:fit-content;max-width:min(580px, calc(100vw - 32px));padding:14px 16px;border-radius:10px;background:#1e1e22;color:#e9e9e4;border:1px solid #33333a;box-shadow:0 12px 40px rgba(0,0,0,.5);font:13px/1.45 system-ui,sans-serif;user-select:text;-webkit-user-select:text');
    bar.id = 'chromemcp-keys-setup'; bar.setAttribute('role', 'note');
    bar.append(el('div', 'font-weight:600;margin-bottom:6px', 'Security keys will not pass through this browser yet'));
    if (v >= 160) {
      bar.append(el('div', 'margin-bottom:10px', 'Its policy lets a page pass them, but not this one. The policy WebAuthenticationRemoteDesktopAllowedOrigins must list ' + location.origin + '; chrome://policy shows what Chrome took.'));
    } else {
      bar.append(el('div', 'margin-bottom:8px', 'Its policy lets a page pass them, but not this one. Before Chrome 160 it must also be started with this switch, after being quit completely (chrome://version shows the command line it has):'));
      bar.append(el('code', 'display:block;margin-bottom:10px;padding:6px 8px;border-radius:6px;background:#101014;word-break:break-all;user-select:all;-webkit-user-select:all', '--webauthn-remote-proxied-requests-allowed-additional-origin=' + location.origin));
    }
    bar.append(el('div', 'color:#9a9a94;margin-bottom:10px', 'Until then a page that asks for a key gets the remote browser\'s own prompt.'));
    const ok = el('button', 'font:inherit;padding:5px 12px;border-radius:6px;cursor:pointer;background:none;color:#e9e9e4;border:1px solid #33333a', 'Dismiss');
    ok.type = 'button'; ok.onclick = () => bar.remove();
    bar.append(ok); document.body.append(bar);
  };
  const ask = m => {
    drop();
    let host, rp;
    try {
      host = new URL(m.origin).hostname;
      rp = m.kind === 'create' ? ((m.options.rp && m.options.rp.id) || host) : (m.options.rpId || host);
    } catch (_) { send({t: 'fallback', rid: m.rid}); return; }
    const back = el('div', 'position:fixed;inset:0;z-index:2147483647;background:rgba(0,0,0,.55);display:flex;align-items:center;justify-content:center;font:14px/1.45 system-ui,sans-serif');
    const box = el('div', 'max-width:460px;margin:16px;padding:20px 22px;border-radius:10px;background:#1e1e22;color:#e9e9e4;border:1px solid #33333a;box-shadow:0 12px 40px rgba(0,0,0,.5)');
    box.setAttribute('role', 'dialog'); box.setAttribute('aria-modal', 'true'); box.id = 'chromemcp-keys';
    box.append(el('div', 'font-size:16px;font-weight:600;margin-bottom:8px', m.kind === 'create' ? 'Register a security key or passkey' : 'Use a security key or passkey'));
    const what = el('div', 'margin-bottom:6px');
    what.append('The page in the remote browser is asking, as ', el('b', 'word-break:break-all', rp), '.');
    box.append(what, el('div', 'color:#9a9a94;margin-bottom:16px;word-break:break-all', 'Page: ' + m.origin));
    const row = el('div', 'display:flex;flex-wrap:wrap;gap:8px');
    const button = (label, css, fn) => { const b = el('button', 'font:inherit;padding:7px 12px;border-radius:6px;cursor:pointer;' + css, label); b.type = 'button'; b.onclick = fn; row.append(b); return b; };
    const mine = button('Use this computer', 'background:#7aa9d8;color:#101014;border:1px solid #7aa9d8;font-weight:600', async () => {
      mine.disabled = true; mine.textContent = 'Waiting for your key…';
      const ac = new AbortController(); cur.ac = ac;
      try {
        const pk = m.kind === 'create' ? PublicKeyCredential.parseCreationOptionsFromJSON(m.options) : PublicKeyCredential.parseRequestOptionsFromJSON(m.options);
        pk.extensions = Object.assign({}, pk.extensions, {remoteDesktopClientOverride: {origin: m.origin, sameOriginWithAncestors: true}});
        const cred = await navigator.credentials[m.kind]({publicKey: pk, signal: ac.signal});
        send({t: 'result', rid: m.rid, credential: cred.toJSON()});
      } catch (e) {
        if (ac.signal.aborted) return;
        if (refused(e)) {
          // The probe thought otherwise (it could not ask, or the browser
          // changed its mind): say what is missing, hand this request to
          // the session's Chrome, and take no more.
          state = 'origin'; hello(); explain();
          send({t: 'fallback', rid: m.rid});
        } else if (e && e.name === 'SecurityError') {
          // Not allowed to answer for that site: the setup is incomplete,
          // or the page asked for a name that is not its own.
          say('This browser would not answer for ' + host + ' (' + e.message + '). Left to the remote browser.');
          send({t: 'fallback', rid: m.rid});
        } else {
          send({t: 'error', rid: m.rid, name: (e && e.name) || 'NotAllowedError', message: (e && e.message) || ''});
        }
      }
      cur.ac = null; drop(m.rid);
    });
    button('Leave it to the remote browser', 'background:none;color:#e9e9e4;border:1px solid #33333a', () => { send({t: 'fallback', rid: m.rid}); drop(m.rid); });
    button('Cancel', 'background:none;color:#9a9a94;border:1px solid #33333a', () => { send({t: 'error', rid: m.rid, name: 'NotAllowedError', message: 'The operation either timed out or was not allowed.'}); drop(m.rid); });
    box.append(row); back.append(box); document.body.append(back);
    cur = {rid: m.rid, el: back, ac: null};
    mine.focus();
  };
  const connect = () => {
    ws = new WebSocket(url);
    ws.onopen = () => { fails = 0; hello(); };
    ws.onmessage = e => {
      let m; try { m = JSON.parse(e.data); } catch (_) { return; }
      if (m.t === 'request') ask(m); else if (m.t === 'cancel') drop(m.rid); else if (m.t === 'notice') say(m.msg);
    };
    ws.onclose = () => { drop(); if (++fails <= 8) setTimeout(connect, Math.min(30000, 1000 * fails * fails)); };
  };
  probe().then(st => { state = st; if (st === 'origin') explain(); connect(); });
}`
