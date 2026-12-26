package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// An exit connects to the public internet and to nothing nearer.
func TestPublicAddr(t *testing.T) {
	attached := []netip.Prefix{netip.MustParsePrefix("2001:4860:1:2::/64"), netip.MustParsePrefix("192.168.1.0/24")}
	for addr, want := range map[string]bool{
		"1.1.1.1": true, "151.101.1.1": true, "2606:4700::1111": true, "2001:4860:1:3::1": true, "::ffff:1.1.1.1": true,
		"127.0.0.1": false, "10.0.64.116": false, "172.16.0.1": false, "192.168.1.1": false, "169.254.169.254": false,
		"100.100.100.100": false, "100.64.0.1": false, "0.0.0.0": false, "224.0.0.1": false, "255.255.255.255": false,
		"198.18.0.1": false, "::1": false, "::": false, "fe80::1": false, "fd7a:115c:a1e0::1": false, "ff02::1": false,
		"::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false,
		"64:ff9b::a00:1": false, "2002:a00:1::1": false, "2001:0:1::1": false, // an IPv4 address inside
		"2001:4860:1:2::99": false, // public, and next door
	} {
		if got := publicAddr(netip.MustParseAddr(addr), attached); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

// testExit is an exit node whose names are the test's: hosts maps the ones it
// knows to addresses here. An address, or a name that is not listed, gets
// what the real one would do.
func testExit(t *testing.T, hosts map[string]string) (*exitNode, *atomic.Int32) {
	t.Helper()
	var dials atomic.Int32
	cfg := &nodeConfig{SessionsDir: t.TempDir(), Exit: true, ExitInfo: exitInfo{Timezone: "Australia/Sydney", Locale: "en-AU"}}
	cfg.exitDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		host, _, _ := net.SplitHostPort(addr)
		if to, ok := hosts[host]; ok {
			return (&net.Dialer{}).DialContext(ctx, network, to)
		}
		if strings.HasSuffix(host, ".test") {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		return dialPublic(ctx, network, addr)
	}
	_, n, _ := testNode(t, cfg)
	n.name = "au"
	return &exitNode{nodeClient: n}, &dials
}

func TestExitTunnel(t *testing.T) {
	// A server that speaks first, says how much it was sent once the client
	// is done, and then closes.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				io.WriteString(c, "hello\n")
				n, _ := io.Copy(io.Discard, c)
				fmt.Fprintf(c, "%d bytes\n", n)
				c.Close()
			}()
		}
	}()
	e, _ := testExit(t, map[string]string{"site.test": ln.Addr().String()})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for range 12 { // twice what is kept warm
		wg.Go(func() {
			c, err := e.dial(ctx, "site.test:443")
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			br := bufio.NewReader(c)
			if l, err := br.ReadString('\n'); l != "hello\n" {
				t.Errorf("greeting %q, %v", l, err)
			}
			c.Write(make([]byte, 300_000))
			if err := closeWrite(c); err != nil {
				t.Error(err)
			}
			if rest, err := io.ReadAll(br); string(rest) != "300000 bytes\n" || err != nil {
				t.Errorf("after closing one way: %q, %v", rest, err)
			}
		})
	}
	wg.Wait()

	for addr, want := range map[string]string{
		"nowhere.test:443":       "no such host",
		"127.0.0.1:22":           errNotPublic.Error(),
		"localhost:22":           errNotPublic.Error(),
		"[::1]:22":               errNotPublic.Error(),
		"100.100.100.100:80":     errNotPublic.Error(),
		"[fd7a:115c:a1e0::1]:80": errNotPublic.Error(),
	} {
		c, err := e.dial(ctx, addr)
		var refused *exitRefusal
		if err == nil {
			c.Close()
		}
		if !errors.As(err, &refused) || !strings.Contains(refused.msg, want) {
			t.Errorf("dial %s: %v, want a refusal with %q", addr, err, want)
		}
	}

	// A node that was not started as an exit is not one.
	_, plain, _ := testNode(t, &nodeConfig{SessionsDir: t.TempDir()})
	if _, err := (&exitNode{nodeClient: plain}).dial(ctx, "site.test:443"); err == nil || !strings.Contains(err.Error(), "not an exit") {
		t.Errorf("a node without -exit: %v", err)
	}
	m := &manager{cfg: &managerConfig{Exits: []*exitNode{{nodeClient: plain}}}}
	if _, _, err := m.exit(ctx, "n1"); err == nil || !strings.Contains(err.Error(), "needs -exit") {
		t.Errorf("using it as one: %v", err)
	}
	if _, _, err := m.exit(ctx, "nz"); err == nil || !strings.Contains(err.Error(), "want one of n1") {
		t.Errorf("an unknown exit: %v", err)
	}
}

// Connections opened ahead of need: closed when nothing uses them, and
// replaced when the exit restarted under them.
func TestExitWarm(t *testing.T) {
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer echo.Close()
	e, dials := testExit(t, map[string]string{"site.test": echo.Listener.Addr().String()})
	count := func() (warm, open int) {
		e.mu.Lock()
		defer e.mu.Unlock()
		return len(e.warm), e.open
	}
	wait := func(want int) {
		t.Helper()
		for range 200 {
			if w, o := count(); w == want && o == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		w, o := count()
		t.Fatalf("%d warm, %d open; want %d", w, o, want)
	}
	e.fill()
	e.fill()
	wait(exitWarm)
	e.mu.Lock()
	for _, c := range e.warm {
		c.(interface{ NetConn() net.Conn }).NetConn().Close() // as if the exit had gone and come back
	}
	e.mu.Unlock()
	c, err := e.dial(t.Context(), "site.test:80")
	if err != nil {
		t.Fatalf("over a dead warm connection: %v", err)
	}
	c.Close()
	if dials.Load() != 1 {
		t.Errorf("the exit dialled %d times", dials.Load())
	}
	wait(exitWarm)
	e.mu.Lock()
	conns := slices.Clone(e.warm)
	e.mu.Unlock()
	for _, c := range conns {
		e.expire(c)
	}
	wait(0)
}

func TestReadSocksRequest(t *testing.T) {
	type rw struct {
		io.Reader
		io.Writer
	}
	greet := "\x05\x01\x00"
	for in, want := range map[string]string{
		greet + "\x05\x01\x00\x03\x07au.test\x01\xbb":                                                      "au.test:443",
		greet + "\x05\x01\x00\x01\x01\x02\x03\x04\x00\x50":                                                 "1.2.3.4:80",
		greet + "\x05\x01\x00\x04\x26\x06\x47\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x11\x11\x00\x50": "[2606:4700::1111]:80",
		greet + "\x05\x03\x00\x01\x01\x02\x03\x04\x00\x50":                                                 "", // UDP
		greet + "\x05\x01\x00\x03\x09a\r\nb: c\r\n\x01\xbb":                                                "", // a header of its own
		greet + "\x05\x01\x00\x03\x00\x01\xbb":                                                             "",
		"GET / HTTP/1.1\r\n\r\n":                                                                           "", // a page that found the port
		greet + "\x05\x01":                                                                                 "",
	} {
		got, err := readSocksRequest(rw{strings.NewReader(in), io.Discard})
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestExitSchema(t *testing.T) {
	b, _ := json.Marshal(sessionStartSchema([]string{"windows"}, nil))
	if strings.Contains(string(b), `"exit"`) {
		t.Errorf("exit offered with none configured: %s", b)
	}
	s := sessionStartSchema([]string{"windows"}, []string{"au", "uk"})
	if got := fmt.Sprint(s.Properties["exit"].Enum); got != "[au uk]" {
		t.Errorf("exits offered: %s", got)
	}
}

// TestExitSessionIntegration drives a session whose traffic leaves through an
// exit, with this machine's Chrome, and looks for traffic that does not. Each
// way around the proxy is tried from a session without an exit first, to show
// that the test would see it.
func TestExitSessionIntegration(t *testing.T) {
	exe := defaultChrome()
	if exe == "" || os.Getenv("CHROMEMCP_TEST_NO_CHROME") != "" {
		t.Skip("no Chrome on PATH")
	}
	// A STUN server, by its address on the network: every UDP packet a page
	// can be got to send.
	stun, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stun.Close()
	var udp atomic.Int32
	go func() {
		b := make([]byte, 2048)
		for {
			if _, _, err := stun.ReadFrom(b); err != nil {
				return
			}
			udp.Add(1)
		}
	}()
	stunAt := fmt.Sprintf("%s:%d", outboundIP(t), stun.LocalAddr().(*net.UDPAddr).Port)

	// The site, and what it can see. "local" is asked for by address, as a
	// page asks for something on the visitor's own machine.
	var mu sync.Mutex
	seen := map[string]http.Header{}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Host+r.URL.Path] = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, "<!doctype html><title>Site</title><h1>hello from %s</h1>", r.Host)
	}))
	defer site.Close()
	saw := func(k string) http.Header {
		mu.Lock()
		defer mu.Unlock()
		return seen[k]
	}
	_, port, _ := net.SplitHostPort(site.Listener.Addr().String())
	local := "http://127.0.0.1:" + port + "/local"

	e, dials := testExit(t, map[string]string{"site.test": site.Listener.Addr().String(), "cdn.test": site.Listener.Addr().String()})
	var down atomic.Bool // the exit has lost its power, or its network
	reach := e.transport.DialContext
	e.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if down.Load() {
			return nil, errors.New("no route to host")
		}
		return reach(ctx, network, addr)
	}
	mgr, err := newManager(&managerConfig{
		SessionsDir: filepath.Join(t.TempDir(), "sessions"), IdentitiesDir: filepath.Join(t.TempDir(), "identities"),
		Chrome: exe, NoSandbox: os.Getenv("CHROMEMCP_NO_SANDBOX") == "1", ViewportW: 900, ViewportH: 600, MaxRunning: 2, Exits: []*exitNode{e},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.shutdown)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	// What a page can do to get past a proxy: a STUN request, and a request
	// to loopback. It answers with the WebRTC candidates it was given.
	probe := fmt.Sprintf(`(async () => {
		await fetch(%q, {mode: "no-cors"}).catch(() => {});
		const pc = new RTCPeerConnection({iceServers: [{urls: "stun:%s"}]}), c = [];
		pc.onicecandidate = e => { if (e.candidate) c.push(e.candidate.candidate); };
		pc.createDataChannel("x");
		await pc.setLocalDescription(await pc.createOffer());
		await new Promise(r => setTimeout(r, 1500));
		return JSON.stringify([c.length, Intl.DateTimeFormat().resolvedOptions().timeZone, navigator.language]);
	})()`, local, stunAt)
	open := func(id, u string) error {
		return mgr.withTab(ctx, id, "", func(ctx context.Context, s *session, tb *tab) error { return navigate(ctx, tb, u, 20*time.Second) })
	}
	run := func(id string) (out string) {
		t.Helper()
		if err := mgr.withTab(ctx, id, "", func(ctx context.Context, s *session, tb *tab) (err error) {
			out, err = evaluate(ctx, tb, probe, 20*time.Second)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}

	direct, err := mgr.start(ctx, startOptions{Device: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	if err := open(direct.meta.ID, site.URL+"/direct"); err != nil {
		t.Fatal(err)
	}
	run(direct.meta.ID)
	if udp.Load() == 0 || saw("127.0.0.1:"+port+"/local") == nil {
		t.Fatalf("without an exit the page's STUN (%d packets) and loopback (%v) requests should both have arrived", udp.Load(), saw("127.0.0.1:"+port+"/local"))
	}
	if dials.Load() != 0 {
		t.Errorf("a session without an exit used it %d times", dials.Load())
	}
	mgr.remove(direct.meta.ID)
	mu.Lock()
	clear(seen)
	mu.Unlock()
	udp.Store(0)

	s, err := mgr.start(ctx, startOptions{Exit: "au"})
	if err != nil {
		t.Fatal(err)
	}
	id := s.meta.ID
	if s.meta.Timezone != "Australia/Sydney" || s.meta.Locale != "en-AU" || !strings.Contains(s.meta.deviceSuffix(), "exit au") {
		t.Errorf("session metadata: %+v", s.meta)
	}
	// Only the exit knows this name.
	if err := open(id, "http://site.test/page"); err != nil {
		t.Fatal(err)
	}
	if h := saw("site.test/page"); h == nil || !strings.HasPrefix(h.Get("Accept-Language"), "en-AU") {
		t.Errorf("the site saw %v", h)
	}
	out := run(id)
	if !strings.Contains(out, "0,") || !strings.Contains(out, "Australia/Sydney") || !strings.Contains(out, "en-AU") {
		t.Errorf("the page found: %s", out)
	}
	if n := udp.Load(); n != 0 {
		t.Errorf("%d UDP packets went around the exit", n)
	}
	if h := saw("127.0.0.1:" + port + "/local"); h != nil {
		t.Error("the page reached loopback")
	}

	// Why a page did not load is the exit's to say.
	if err := open(id, "http://nowhere.test/"); err == nil || !strings.Contains(err.Error(), "exit au: connecting to nowhere.test:80") || !strings.Contains(err.Error(), "no such host") {
		t.Errorf("a name that does not exist: %v", err)
	}
	if err := open(id, "http://10.0.0.1/"); err == nil || !strings.Contains(err.Error(), errNotPublic.Error()) {
		t.Errorf("a private address: %v", err)
	}

	// Parked and resumed, it still leaves by the same way.
	if err := open(id, "http://cdn.test/tab"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.park()
	if s.exit != nil {
		t.Error("a parked session keeps its proxy")
	}
	s.mu.Unlock()
	mu.Lock()
	clear(seen)
	mu.Unlock()
	if _, err := mgr.running(ctx, id); err != nil {
		t.Fatal(err)
	}
	if saw("cdn.test/tab") == nil {
		t.Error("the resumed session's tab was not loaded through the exit")
	}

	// With the exit gone, pages fail, and so does resuming.
	down.Store(true)
	e.transport.CloseIdleConnections()
	e.mu.Lock()
	for _, c := range e.warm {
		c.Close()
	}
	e.mu.Unlock()
	before := dials.Load()
	if err := open(id, site.URL+"/around"); err == nil || saw(site.Listener.Addr().String()+"/around") != nil {
		t.Errorf("with the exit down a page loaded: %v", err)
	}
	s.mu.Lock()
	s.park()
	s.mu.Unlock()
	if _, err := mgr.running(ctx, id); err == nil || !strings.Contains(err.Error(), "exit node au") {
		t.Errorf("resuming with the exit down: %v", err)
	}
	if _, err := mgr.start(ctx, startOptions{Exit: "au"}); err == nil {
		t.Error("a session started with its exit down")
	}
	if dials.Load() != before {
		t.Error("the exit was reached after all")
	}
}

// outboundIP is this machine's own address on its network.
func outboundIP(t *testing.T) string {
	t.Helper()
	c, err := net.Dial("udp4", "192.0.2.1:9") // sends nothing
	if err != nil {
		t.Skipf("no network: %v", err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}
