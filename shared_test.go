package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
)

func TestNormalizeDomains(t *testing.T) {
	got, err := normalizeDomains([]string{" Google.com ", "https://youtube.com/", ".google.com", "*.example.org"})
	if err != nil || strings.Join(got, " ") != "example.org google.com youtube.com" {
		t.Errorf("got %v %v", got, err)
	}
	for _, bad := range []string{"localhost", "a.b/c", "user@a.b"} {
		if _, err := normalizeDomains([]string{bad}); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
	for domain, want := range map[string]bool{".google.com": true, "accounts.google.com": true, "google.com": true,
		"notgoogle.com": false, ".google.com.au": false, "youtube.com": false} {
		if got := domainShared(domain, []string{"google.com"}); got != want {
			t.Errorf("domainShared(%q) = %v", domain, got)
		}
	}
}

func testCookie(name, value, domain string, expires time.Time) *network.Cookie {
	c := &network.Cookie{Name: name, Value: value, Domain: domain, Path: "/", Secure: true, Expires: -1, Session: true,
		Priority: network.CookiePriorityMedium, SourceScheme: network.CookieSourceSchemeSecure}
	if !expires.IsZero() {
		c.Expires, c.Session = float64(expires.Unix()), false
	}
	return c
}

func cookieNames(cs []*network.Cookie) string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Name+"="+c.Value)
	}
	sortStrings(out)
	return strings.Join(out, " ")
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// The jar's rules, without a browser: who wins when, and that two sessions
// settle instead of handing the same cookie back and forth.
func TestSharedExchange(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"a", "b", "c"} {
		os.MkdirAll(filepath.Join(dir, id), 0o700)
	}
	st := newSharedStore(dir)
	if _, err := st.set("google", []string{"a", "b"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.set("other", []string{"b"}, nil); err == nil {
		t.Error("an identity in two shared sign-ins: want error")
	}
	year := time.Now().Add(365 * 24 * time.Hour)
	var sa, sb shareState

	// The first session fills an empty jar from its snapshot, whatever it
	// was told about who goes first; only the shared sites' cookies go in.
	apply, err := st.exchange("google", "a", []*network.Cookie{
		testCookie("SID", "one", ".google.com", year), testCookie("x", "1", ".example.com", year),
		testCookie("gone", "1", ".google.com", time.Now().Add(-time.Hour))}, &sa, true, "s-a")
	if err != nil || len(apply) != 0 {
		t.Fatalf("seeding: %v %v", cookieNames(apply), err)
	}
	if l := st.list(); len(l) != 1 || l[0].Cookies != 1 || l[0].UpdatedBy != "s-a" {
		t.Fatalf("after seeding: %+v", l)
	}
	// It rotates its cookie and gains one; both go to the jar.
	st.exchange("google", "a", []*network.Cookie{testCookie("SID", "two", ".google.com", year), testCookie("LSID", "l", "accounts.google.com", year)}, &sa, false, "s-a")
	// A session starting from the old snapshot gets the jar's, not its own.
	apply, _ = st.exchange("google", "b", []*network.Cookie{testCookie("SID", "one", ".google.com", year), testCookie("B", "b", ".youtube.com", year)}, &sb, true, "s-b")
	if got := cookieNames(apply); got != "LSID=l SID=two" {
		t.Errorf("a starting session takes the jar's: %q", got)
	}
	// What only it had went in, and reaches the first.
	apply, _ = st.exchange("google", "a", []*network.Cookie{testCookie("SID", "two", ".google.com", year), testCookie("LSID", "l", "accounts.google.com", year)}, &sa, false, "s-a")
	if got := cookieNames(apply); got != "B=b" {
		t.Errorf("the first session should get the second's own cookie: %q", got)
	}
	// Settled: nothing moves, and the jar does not change.
	all := []*network.Cookie{testCookie("SID", "two", ".google.com", year), testCookie("LSID", "l", "accounts.google.com", year), testCookie("B", "b", ".youtube.com", year)}
	before := st.all["google"].Version
	for i := 0; i < 3; i++ {
		a1, _ := st.exchange("google", "a", all, &sa, false, "s-a")
		a2, _ := st.exchange("google", "b", all, &sb, false, "s-b")
		if len(a1)+len(a2) != 0 {
			t.Fatalf("round %d: cookies still moving: %q %q", i, cookieNames(a1), cookieNames(a2))
		}
	}
	if st.all["google"].Version != before {
		t.Errorf("a settled jar changed: %d -> %d", before, st.all["google"].Version)
	}
	// A re-authentication in the second reaches the first; a sign-out there
	// (the cookie gone) takes nothing away from the first.
	st.exchange("google", "b", []*network.Cookie{testCookie("SID", "three", ".google.com", year)}, &sb, false, "s-b")
	apply, _ = st.exchange("google", "a", all, &sa, false, "s-a")
	if got := cookieNames(apply); got != "SID=three" {
		t.Errorf("a change in one session should reach the other alone: %q", got)
	}
	// Saving an identity makes its cookies the jar's newest.
	if n := st.absorb("a", []*network.Cookie{testCookie("SID", "saved", ".google.com", year), testCookie("x", "1", ".example.com", year)}, "s-x"); n != 1 {
		t.Errorf("absorbed %d", n)
	}
	apply, _ = st.exchange("google", "b", []*network.Cookie{testCookie("SID", "three", ".google.com", year)}, &sb, false, "s-b")
	if got := cookieNames(apply); got != "SID=saved" {
		t.Errorf("a saved identity's cookie should reach a running session: %q", got)
	}
	// It survives a restart, and an identity that left is refused.
	st2 := newSharedStore(dir)
	if l := st2.list(); len(l) != 1 || l[0].Cookies != 3 || strings.Join(l[0].Identities, ",") != "a,b" {
		t.Errorf("reloaded: %+v", l)
	}
	st2.dropIdentity("b")
	if _, err := st2.exchange("google", "b", nil, &sb, false, "s-b"); err != errNotShared {
		t.Errorf("an identity that left: %v", err)
	}
	// Narrowing the sites drops the others' cookies.
	if g, _ := st2.set("google", []string{"a"}, []string{"youtube.com"}); len(g.Cookies) != 1 {
		t.Errorf("after narrowing to youtube.com: %d cookies", len(g.Cookies))
	}
	if err := st2.remove("google"); err != nil || len(newSharedStore(dir).list()) != 0 {
		t.Errorf("remove: %v", err)
	}
}

func setCookie(t *testing.T, ctx context.Context, mgr *manager, sid, name, value, domain string) {
	t.Helper()
	exp := float64(time.Now().Add(24 * time.Hour).Unix())
	err := mgr.withTab(ctx, sid, "", func(ctx context.Context, _ *session, tb *tab) error {
		return chromedp.Run(tb.ctx, chromedp.ActionFunc(func(ctx context.Context) error {
			p := cookieParam(&network.Cookie{Name: name, Value: value, Domain: domain, Path: "/", Secure: true, Expires: exp}, time.Now())
			return storage.SetCookies([]*network.CookieParam{p}).Do(ctx)
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
}

func cookieValue(t *testing.T, ctx context.Context, mgr *manager, sid, name string) string {
	t.Helper()
	var out string
	err := mgr.withTab(ctx, sid, "", func(ctx context.Context, _ *session, tb *tab) error {
		return chromedp.Run(tb.ctx, chromedp.ActionFunc(func(ctx context.Context) error {
			cs, err := storage.GetCookies().Do(ctx)
			for _, c := range cs {
				if c.Name == name {
					out = c.Value
				}
			}
			return err
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Sessions of an identity that shares a sign-in: a later one starts with
// what an earlier one ended with rather than the identity's snapshot, and
// two running ones pass a changed cookie between them.
func TestSharedSignIn(t *testing.T) {
	mgr := testChrome(t)
	defer func(d time.Duration) { sharedInterval = d }(sharedInterval)
	sharedInterval = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// An identity signed in as "one".
	s0, err := mgr.start(ctx, startOptions{Device: nativeDevice})
	if err != nil {
		t.Fatal(err)
	}
	setCookie(t, ctx, mgr, s0.meta.ID, "SID", "one", ".login.test")
	setCookie(t, ctx, mgr, s0.meta.ID, "OTHER", "mine", ".elsewhere.test")
	s0.mu.Lock()
	s0.park()
	_, err = mgr.identities.save("me", "", s0.meta.ID, "linux", s0.dir, false)
	s0.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	mgr.remove(s0.meta.ID)
	if _, err := mgr.shared.set("login", []string{"me"}, []string{"login.test"}); err != nil {
		t.Fatal(err)
	}
	eventually := func(what string, ok func() bool) {
		t.Helper()
		for i := 0; i < 100; i++ {
			if ok() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("never happened: %s", what)
	}
	jar := func(name string) string {
		mgr.shared.mu.Lock()
		defer mgr.shared.mu.Unlock()
		for _, c := range mgr.shared.all["login"].Cookies {
			if c.Cookie.Name == name {
				return c.Cookie.Value
			}
		}
		return ""
	}

	// The first session fills the jar from the snapshot; its sign-in then
	// moves on (a site rotating its cookie, the owner signing in again).
	a, err := mgr.start(ctx, startOptions{Device: nativeDevice, Identity: "me"})
	if err != nil {
		t.Fatal(err)
	}
	if jar("SID") != "one" || jar("OTHER") != "" {
		t.Fatalf("the jar after the first session started: SID %q, OTHER %q", jar("SID"), jar("OTHER"))
	}
	setCookie(t, ctx, mgr, a.meta.ID, "SID", "two", ".login.test")
	setCookie(t, ctx, mgr, a.meta.ID, "LSID", "new", "accounts.login.test")
	eventually("the jar takes the running session's changes", func() bool { return jar("SID") == "two" && jar("LSID") == "new" })

	// A second session starts from the jar, not the snapshot; the rest of
	// the snapshot is still its own.
	b, err := mgr.start(ctx, startOptions{Device: nativeDevice, Identity: "me"})
	if err != nil {
		t.Fatal(err)
	}
	if got := cookieValue(t, ctx, mgr, b.meta.ID, "SID"); got != "two" {
		t.Errorf("a new session's SID: %q, want the jar's", got)
	}
	if cookieValue(t, ctx, mgr, b.meta.ID, "LSID") != "new" || cookieValue(t, ctx, mgr, b.meta.ID, "OTHER") != "mine" {
		t.Errorf("a new session's other cookies: LSID %q, OTHER %q", cookieValue(t, ctx, mgr, b.meta.ID, "LSID"), cookieValue(t, ctx, mgr, b.meta.ID, "OTHER"))
	}
	// A change in one reaches the other while both run.
	setCookie(t, ctx, mgr, b.meta.ID, "SID", "three", ".login.test")
	eventually("a running session takes another's change", func() bool { return cookieValue(t, ctx, mgr, a.meta.ID, "SID") == "three" })
	// What a session ends with is in the jar as it parks, without waiting
	// for the next round.
	sharedInterval = time.Hour
	b.mu.Lock()
	b.park()
	b.mu.Unlock()
	a.mu.Lock()
	a.park()
	a.mu.Unlock()
	c, err := mgr.start(ctx, startOptions{Device: nativeDevice, Identity: "me"})
	if err != nil {
		t.Fatal(err)
	}
	setCookie(t, ctx, mgr, c.meta.ID, "SID", "four", ".login.test")
	c.mu.Lock()
	c.park()
	c.mu.Unlock()
	if jar("SID") != "four" {
		t.Errorf("the jar after a park: SID %q", jar("SID"))
	}
	// The jar's file, with cookies as Chrome reports them, reads back.
	if l := newSharedStore(mgr.cfg.IdentitiesDir).list(); len(l) != 1 || l[0].Cookies != 2 {
		t.Errorf("the jar reloaded from disk: %+v", l)
	}
	// And a parked session resumes with the jar's.
	if got := cookieValue(t, ctx, mgr, a.meta.ID, "SID"); got != "four" {
		t.Errorf("a resumed session's SID: %q", got)
	}
}
