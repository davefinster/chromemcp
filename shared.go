package main

// Shared sign-ins: one living cookie jar for a site, kept in step across
// every session of the identities that share it.
//
// An identity is a snapshot. A session started from one works on a copy,
// and whatever its Chrome does to the cookies afterwards -- a site rotating
// its session cookies as it is used, a re-authentication the owner did in
// the live view -- dies with the session unless someone saves the identity
// again. A site that rotates its sign-in (Google does, every few minutes of
// use) therefore sees each new session arrive with older cookies than the
// last one left with, and sooner or later asks the owner to sign in again;
// and a sign-in done on one device's identity does nothing for another's.
//
// A shared sign-in fixes both for the sites it names. It is a jar on this
// server, beside the identities, holding those sites' cookies as last seen
// in any session. A session started from a member identity takes the jar's
// cookies over its snapshot's before it loads a page, then trades with the
// jar twice a minute for as long as it runs, and once more as it is parked:
// what changed in its Chrome goes to the jar, what changed in the jar since
// it last looked comes to its Chrome. So signing in (or being re-asked) in
// one session reaches the others that are running within a minute, and
// every later session starts from where the last one ended, whichever
// device or node it runs on: the cookies travel over DevTools, as an
// identity's do (cookies.go).
//
// Only the named sites' cookies are shared. Everything else in a profile --
// other sites, local storage, what a bot check left behind for one
// device -- stays the session's own. A cookie that disappears from a
// session (a sign-out) is not removed anywhere else; a site that signs the
// account out everywhere does that on its own side.
//
// It is opt-in, per identity (identity_share), because it changes what an
// identity is: for those sites, no longer a copy.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
)

// sharedDefaultName and sharedDefaultDomains are what identity_share uses
// when not told: the sign-in most identities exist for.
const sharedDefaultName = "google"

var sharedDefaultDomains = []string{"google.com", "youtube.com"}

// sharedInterval is how often a running session trades with the jar.
var sharedInterval = 30 * time.Second

// sharedLogin is one shared sign-in, as its file holds it.
type sharedLogin struct {
	Name       string                   `json:"name"`
	Identities []string                 `json:"identities"`
	Domains    []string                 `json:"domains"`
	Version    int64                    `json:"version"` // counts changes to Cookies
	Updated    time.Time                `json:"updated"`
	UpdatedBy  string                   `json:"updated_by,omitempty"` // the session that last changed it
	Cookies    map[string]*sharedCookie `json:"cookies"`
}

type sharedCookie struct {
	Cookie  *network.Cookie `json:"cookie"`
	Version int64           `json:"version"` // the jar's version when it last changed
}

// sharedStore is the shared sign-ins of one server, under
// <identities>/.shared (a name no identity can have).
type sharedStore struct {
	dir string
	mu  sync.Mutex
	all map[string]*sharedLogin
}

var errNotShared = errors.New("the identity no longer shares a sign-in")

func newSharedStore(identitiesDir string) *sharedStore {
	st := &sharedStore{dir: filepath.Join(identitiesDir, ".shared"), all: map[string]*sharedLogin{}}
	ents, _ := os.ReadDir(st.dir)
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(st.dir, e.Name()))
		if err != nil {
			continue
		}
		var g sharedLogin
		if err := json.Unmarshal(b, &g); err != nil || g.Name+".json" != e.Name() {
			logf("shared sign-in %s: unreadable, ignored: %v", e.Name(), err)
			continue
		}
		if g.Cookies == nil {
			g.Cookies = map[string]*sharedCookie{}
		}
		st.all[g.Name] = &g
	}
	return st
}

// saveLocked writes one shared sign-in's file. Caller holds st.mu.
func (st *sharedStore) saveLocked(g *sharedLogin) error {
	if err := os.MkdirAll(st.dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	path := filepath.Join(st.dir, g.Name+".json")
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// normalizeDomains checks a list of sites and returns it tidied.
func normalizeDomains(in []string) ([]string, error) {
	var out []string
	for _, d := range in {
		d = strings.ToLower(strings.TrimSpace(d))
		d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
		d = strings.Trim(strings.TrimPrefix(d, "*."), "./")
		if d == "" {
			continue
		}
		if strings.ContainsAny(d, "/:@ ") || !strings.Contains(d, ".") {
			return nil, fmt.Errorf("domain %q: want a site's domain, such as google.com", d)
		}
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out, nil
}

// set creates a shared sign-in or changes who shares it and for which
// sites. The cookies it holds are kept, less those of sites dropped.
func (st *sharedStore) set(name string, identities, domains []string) (*sharedLogin, error) {
	if err := checkIdentityName(name); err != nil {
		return nil, fmt.Errorf("shared sign-in name: %w", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, id := range identities {
		for _, o := range st.all {
			if o.Name != name && slices.Contains(o.Identities, id) {
				return nil, fmt.Errorf("identity %q already shares the sign-in %q; an identity shares one", id, o.Name)
			}
		}
	}
	g := st.all[name]
	if g == nil {
		g = &sharedLogin{Name: name, Cookies: map[string]*sharedCookie{}, Updated: time.Now()}
		if len(domains) == 0 {
			domains = sharedDefaultDomains
		}
	}
	g.Identities = append([]string(nil), identities...)
	sort.Strings(g.Identities)
	if len(domains) > 0 {
		g.Domains = append([]string(nil), domains...)
		for k, c := range g.Cookies {
			if !domainShared(c.Cookie.Domain, g.Domains) {
				delete(g.Cookies, k)
			}
		}
	}
	st.all[name] = g
	if err := st.saveLocked(g); err != nil {
		return nil, err
	}
	cp := *g
	return &cp, nil
}

// remove forgets a shared sign-in and its jar.
func (st *sharedStore) remove(name string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.all[name] == nil {
		return fmt.Errorf("no shared sign-in %q", name)
	}
	delete(st.all, name)
	return os.Remove(filepath.Join(st.dir, name+".json"))
}

// dropIdentity takes a deleted identity out of whatever it shared.
func (st *sharedStore) dropIdentity(identity string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, g := range st.all {
		if i := slices.Index(g.Identities, identity); i >= 0 {
			g.Identities = slices.Delete(g.Identities, i, i+1)
			if err := st.saveLocked(g); err != nil {
				logf("shared sign-in %s: %v", g.Name, err)
			}
		}
	}
}

// sharedInfo describes a shared sign-in without its cookies.
type sharedInfo struct {
	Name       string
	Identities []string
	Domains    []string
	Cookies    int
	Updated    time.Time
	UpdatedBy  string
}

func (st *sharedStore) list() []sharedInfo {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []sharedInfo
	for _, g := range st.all {
		out = append(out, sharedInfo{g.Name, append([]string(nil), g.Identities...), append([]string(nil), g.Domains...), len(g.Cookies), g.Updated, g.UpdatedBy})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// forIdentity names the shared sign-in an identity is part of, and its
// sites; "" when it shares none.
func (st *sharedStore) forIdentity(identity string) (string, []string) {
	if identity == "" {
		return "", nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, g := range st.all {
		if slices.Contains(g.Identities, identity) {
			return g.Name, append([]string(nil), g.Domains...)
		}
	}
	return "", nil
}

// domainShared reports whether a cookie's domain is one of the sites or
// under one.
func domainShared(cookieDomain string, domains []string) bool {
	d := strings.ToLower(strings.TrimPrefix(cookieDomain, "."))
	for _, s := range domains {
		if d == s || strings.HasSuffix(d, "."+s) {
			return true
		}
	}
	return false
}

// cookieKey is what makes two cookies the same cookie.
func cookieKey(c *network.Cookie) string {
	pk := ""
	if c.PartitionKey != nil {
		pk = fmt.Sprintf("%s|%v", c.PartitionKey.TopLevelSite, c.PartitionKey.HasCrossSiteAncestor)
	}
	return c.Name + "\x00" + c.Domain + "\x00" + c.Path + "\x00" + pk
}

// cookiePrint is what makes one worth sending on: its value, and its expiry
// to the day (a site that only pushes the expiry along with every request
// must not make every session trade every cookie every time).
func cookiePrint(c *network.Cookie) string {
	day := int64(-1)
	if c.Expires > 0 {
		day = int64(c.Expires) / 86400
	}
	return fmt.Sprintf("%d\x00%s", day, c.Value)
}

func cookieExpired(c *network.Cookie, now time.Time) bool {
	return c.Expires > 0 && time.Unix(0, int64(c.Expires*1e9)).Before(now)
}

// shareState is what one session knows of the jar.
type shareState struct {
	known map[string]string // cookie key -> the print this session last had, or was given
	seen  int64             // the jar's version this session is level with
}

// exchange trades one session's cookies with a jar: local is the session's
// cookies for the jar's sites, and what comes back is for its Chrome to
// set. With jarFirst -- a session just started from its identity's
// snapshot -- everything in the jar wins, since the snapshot is the older
// of the two; otherwise what changed in the session since it last traded
// goes in first, and what changed in the jar comes out.
func (st *sharedStore) exchange(name, identity string, local []*network.Cookie, state *shareState, jarFirst bool, by string) ([]*network.Cookie, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	g := st.all[name]
	if g == nil || !slices.Contains(g.Identities, identity) {
		return nil, errNotShared
	}
	if state.known == nil {
		state.known = map[string]string{}
	}
	now := time.Now()
	changed := false
	put := func(key string, c *network.Cookie) {
		g.Version++
		g.Cookies[key] = &sharedCookie{Cookie: c, Version: g.Version}
		changed = true
	}
	for key, hc := range g.Cookies {
		if cookieExpired(hc.Cookie, now) {
			delete(g.Cookies, key)
			changed = true
		}
	}
	var apply []*network.Cookie
	jarFirst = jarFirst && len(g.Cookies) > 0
	for _, c := range local {
		if !domainShared(c.Domain, g.Domains) || cookieExpired(c, now) {
			continue
		}
		key, print := cookieKey(c), cookiePrint(c)
		hc := g.Cookies[key]
		if jarFirst && hc != nil {
			continue // the jar's is the newer; it is applied below
		}
		if state.known[key] == print {
			continue
		}
		state.known[key] = print
		if hc == nil || cookiePrint(hc.Cookie) != print {
			put(key, c)
		}
	}
	for key, hc := range g.Cookies {
		if !jarFirst && hc.Version <= state.seen {
			continue
		}
		if print := cookiePrint(hc.Cookie); state.known[key] != print {
			state.known[key] = print
			apply = append(apply, hc.Cookie)
		}
	}
	state.seen = g.Version
	if changed {
		g.Updated, g.UpdatedBy = now, by
		if err := st.saveLocked(g); err != nil {
			return apply, err
		}
	}
	return apply, nil
}

// absorb puts an identity's freshly saved cookies into the jar it shares,
// as the newest: saving an identity is the owner saying "this is it".
func (st *sharedStore) absorb(identity string, cookies []*network.Cookie, by string) int {
	name, _ := st.forIdentity(identity)
	if name == "" {
		return 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	g := st.all[name]
	if g == nil {
		return 0
	}
	now := time.Now()
	n := 0
	for _, c := range cookies {
		if !domainShared(c.Domain, g.Domains) || cookieExpired(c, now) {
			continue
		}
		key := cookieKey(c)
		if hc := g.Cookies[key]; hc != nil && cookiePrint(hc.Cookie) == cookiePrint(c) {
			continue
		}
		g.Version++
		g.Cookies[key] = &sharedCookie{Cookie: c, Version: g.Version}
		n++
	}
	if n > 0 {
		g.Updated, g.UpdatedBy = now, by
		if err := st.saveLocked(g); err != nil {
			logf("shared sign-in %s: %v", g.Name, err)
		}
	}
	return n
}

// cookieParam is a cookie as Chrome is asked to set it; nil for one that
// has expired.
func cookieParam(c *network.Cookie, now time.Time) *network.CookieParam {
	p := &network.CookieParam{
		Name:         c.Name,
		Value:        c.Value,
		Domain:       c.Domain,
		Path:         c.Path,
		Secure:       c.Secure,
		HTTPOnly:     c.HTTPOnly,
		SameSite:     c.SameSite,
		Priority:     c.Priority,
		SourceScheme: c.SourceScheme,
		SourcePort:   c.SourcePort,
		PartitionKey: c.PartitionKey,
	}
	if c.Expires > 0 {
		exp := time.Unix(0, int64(c.Expires*1e9))
		if exp.Before(now) {
			return nil
		}
		t := cdp.TimeSinceEpoch(exp)
		p.Expires = &t
	}
	return p
}

// shareSync keeps one running session in step with the jar its identity
// shares. It has a DevTools connection of its own, and never takes the
// session's lock: an agent's action holds that for as long as it runs.
type shareSync struct {
	store    *sharedStore
	name     string // the shared sign-in
	identity string
	session  string // the session's id, for the jar's "updated by"
	conn     *cdpConn

	mu    sync.Mutex // one trade at a time: the ticker's, and park's last
	state shareState

	stop chan struct{}
	done chan struct{}
}

// startShare connects the session to the jar its identity shares, if it
// shares one, and does the first trade before returning. jarFirst is for a
// session that has just started. Caller holds s.mu.
func (s *session) startShare(ctx context.Context, jarFirst bool) {
	if s.share != nil || s.chrome == nil {
		return
	}
	store := s.mgr.shared
	name, _ := store.forIdentity(s.meta.Identity)
	if name == "" {
		return
	}
	conn, err := dialCDP(ctx, s.chrome.wsURL(), logf)
	if err != nil {
		logf("session %s: shared sign-in %s: %v", s.meta.ID, name, err)
		return
	}
	go conn.events(func(*cdproto.Message) {})
	y := &shareSync{store: store, name: name, identity: s.meta.Identity, session: s.meta.ID, conn: conn,
		stop: make(chan struct{}), done: make(chan struct{})}
	tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	in, out, err := y.trade(tctx, jarFirst)
	cancel()
	if err != nil {
		logf("session %s: shared sign-in %s: %v", s.meta.ID, name, err)
		if errors.Is(err, errNotShared) || conn.dead() {
			conn.close()
			return
		}
	} else {
		logf("session %s: shared sign-in %s: took %d cookies from it, gave %d", s.meta.ID, name, in, out)
	}
	s.share = y
	go y.run()
}

// stopShare ends the session's trading, with one last trade while its
// Chrome is still up when final. Caller holds s.mu.
func (s *session) stopShare(final bool) {
	y := s.share
	if y == nil {
		return
	}
	s.share = nil
	close(y.stop)
	<-y.done
	if final && !y.conn.dead() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if _, _, err := y.trade(ctx, false); err != nil && !errors.Is(err, errNotShared) {
			logf("session %s: shared sign-in %s: %v", y.session, y.name, err)
		}
		cancel()
	}
	y.conn.close()
}

func (y *shareSync) run() {
	defer close(y.done)
	t := time.NewTicker(sharedInterval)
	defer t.Stop()
	for {
		select {
		case <-y.stop:
			return
		case <-y.conn.closed:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			_, _, err := y.trade(ctx, false)
			cancel()
			if errors.Is(err, errNotShared) {
				return
			}
			if err != nil && !y.conn.dead() {
				logf("session %s: shared sign-in %s: %v", y.session, y.name, err)
			}
		}
	}
}

// trade does one exchange with the jar and reports how many cookies came
// in to the session's Chrome and how many of its own it had to offer.
func (y *shareSync) trade(ctx context.Context, jarFirst bool) (in, out int, err error) {
	y.mu.Lock()
	defer y.mu.Unlock()
	name, domains := y.store.forIdentity(y.identity)
	if name != y.name {
		return 0, 0, errNotShared
	}
	var res struct {
		Cookies []*network.Cookie `json:"cookies"`
	}
	if err := y.conn.call(ctx, "", "Storage.getCookies", nil, &res); err != nil {
		return 0, 0, fmt.Errorf("reading cookies: %w", err)
	}
	var local []*network.Cookie
	for _, c := range res.Cookies {
		if domainShared(c.Domain, domains) {
			local = append(local, c)
		}
	}
	apply, err := y.store.exchange(y.name, y.identity, local, &y.state, jarFirst, y.session)
	if err != nil && len(apply) == 0 {
		return 0, len(local), err
	}
	now := time.Now()
	var params []*network.CookieParam
	for _, c := range apply {
		if p := cookieParam(c, now); p != nil {
			params = append(params, p)
		}
	}
	if len(params) == 0 {
		return 0, len(local), err
	}
	if serr := y.conn.call(ctx, "", "Storage.setCookies", map[string]any{"cookies": params}, nil); serr != nil {
		// One cookie Chrome will not take fails them all: one at a time,
		// and the rest get in.
		set := 0
		for _, p := range params {
			if y.conn.call(ctx, "", "Storage.setCookies", map[string]any{"cookies": []*network.CookieParam{p}}, nil) == nil {
				set++
			}
		}
		if set == 0 {
			return 0, len(local), fmt.Errorf("setting %d cookies: %w", len(params), serr)
		}
		return set, len(local), err
	}
	return len(params), len(local), err
}

// attachShare connects the running sessions whose identity shares a sign-in
// and that are not trading yet: what a new or changed shared sign-in does
// for the sessions already up. Theirs go in first, being what is live. A
// session in the middle of an action is left for its next start.
func (m *manager) attachShare(ctx context.Context) (joined, busy int) {
	for _, s := range m.list() {
		if name, _ := m.shared.forIdentity(s.meta.Identity); name == "" {
			continue
		}
		if !s.mu.TryLock() {
			if s.isRunningQuick() {
				busy++
			}
			continue
		}
		if s.isRunning() && s.share == nil {
			if s.startShare(ctx, false); s.share != nil {
				joined++
			}
		}
		s.mu.Unlock()
	}
	return joined, busy
}
