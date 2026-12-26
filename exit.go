package main

// Sessions whose traffic leaves through another machine: session_start's
// exit. Chrome runs where it always does; an exit node -- a small computer on
// somebody's home connection in another country -- makes its connections, so
// a site sees that connection's address and answers as it would there.
//
//	Chrome ── SOCKS5, loopback ──▶ server ── mutual TLS, CONNECT ──▶ chromemcp node -exit ──▶ the site
//
// The exit is a node (node.go) started with -exit, which need not have a
// Chrome at all. It takes CONNECT host:port on the port and with the
// certificates the rest of a node's API uses, looks the name up itself, and
// connects to public addresses only: a page is somebody else's code, and
// must not find the exit's own network at the other end.
//
// The server runs a SOCKS5 proxy on loopback for each such session and
// starts Chrome with that as its one way out. Nothing falls back to a direct
// connection. An exit that is down is a session that does not start, or a
// page that does not load; a page loaded from the wrong country would look
// like an answer.
//
// A proxy setting covers less of Chrome than it seems to, so flags closes the
// rest (measured on Chrome 158; TestExitSessionIntegration checks each one):
//
//   - WebRTC sends UDP to a page's STUN server past the proxy, and hands the
//     page the address it came back from.
//   - Chrome connects to localhost and link-local addresses directly,
//     whatever the proxy.
//   - Parts of Chrome other than page loads look names up themselves.
//
// QUIC is not among them: Chrome does not use it through a SOCKS proxy.

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// exitInfo is what an exit says of itself in GET /v1/info. Its presence is
// what makes a node an exit.
type exitInfo struct {
	// The time zone and language of the place it is in, which a session that
	// names no others gets: a browser in Sydney set to UTC is an odd one.
	Timezone string `json:"timezone,omitempty"`
	Locale   string `json:"locale,omitempty"`
}

// ---- the node's side ----

// exitDialTimeout is how long an exit tries to reach a site.
const exitDialTimeout = 20 * time.Second

var errNotPublic = errors.New("not a public address")

// Addresses that are not the public internet, beyond the ones net/netip can
// name (private, loopback, link-local, multicast, unspecified).
var notPublic = func() (out []netip.Prefix) {
	for _, p := range []string{
		"0.0.0.0/8", "100.64.0.0/10" /* carrier NAT, and Tailscale */, "192.0.0.0/24", "192.0.2.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/32", "2002::/16" /* Teredo and 6to4, which carry an IPv4 address inside */, "2001:db8::/32",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

var globalIPv6 = netip.MustParsePrefix("2000::/3")

// publicAddr reports whether ip is on the public internet, and not on one of
// the networks this machine is attached to. The second half is for IPv6,
// where the house's own machines have public addresses.
func publicAddr(ip netip.Addr, attached []netip.Prefix) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !globalIPv6.Contains(ip)) {
		return false
	}
	for _, list := range [][]netip.Prefix{notPublic, attached} {
		for _, p := range list {
			if p.Contains(ip) {
				return false
			}
		}
	}
	return true
}

// attachedNetworks are the networks this machine has an address on.
func attachedNetworks() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out, nil
}

// dialPublic connects to a public address. The check is made on the address
// about to be connected to, after the name has been looked up, so a name
// that resolves to a private address is refused like the address itself.
func dialPublic(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: exitDialTimeout, ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		attached, err := attachedNetworks()
		if err != nil {
			return err
		}
		if !publicAddr(ap.Addr(), attached) {
			return errNotPublic
		}
		return nil
	}}
	return d.DialContext(ctx, network, addr)
}

// connect answers CONNECT host:port: a connection from here to there.
func (ns *nodeServer) connect(w http.ResponseWriter, r *http.Request) {
	if !ns.cfg.Exit {
		nodeError(w, http.StatusForbidden, errors.New("this node is not an exit: it was not started with -exit"))
		return
	}
	if _, _, err := net.SplitHostPort(r.Host); err != nil {
		nodeError(w, http.StatusBadRequest, err)
		return
	}
	dial := ns.cfg.exitDial
	if dial == nil {
		dial = dialPublic
	}
	ctx, cancel := context.WithTimeout(r.Context(), exitDialTimeout)
	site, err := dial(ctx, "tcp", r.Host)
	cancel()
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, errNotPublic) {
			code = http.StatusForbidden
		}
		nodeError(w, code, err)
		return
	}
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		site.Close()
		nodeError(w, http.StatusInternalServerError, err)
		return
	}
	if _, err := io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n"); err != nil {
		c.Close()
		site.Close()
		return
	}
	splice(&bufferedConn{Conn: c, r: rw.Reader}, site)
}

// bufferedConn is a connection some of whose bytes a reader already holds.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (c *bufferedConn) CloseWrite() error { return closeWrite(c.Conn) }

func closeWrite(c net.Conn) error {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

// spliceLinger is how long one side of a connection may go on sending after
// the other has finished. A browser finishes by closing altogether, which
// looks the same from here as having no more to say.
const spliceLinger = time.Minute

// splice copies between two connections until both are done, and closes them.
func splice(a, b net.Conn) {
	one := func(dst, src net.Conn) {
		if _, err := io.Copy(dst, src); err != nil {
			a.Close()
			b.Close()
			return
		}
		closeWrite(dst)
		dst.SetReadDeadline(time.Now().Add(spliceLinger))
	}
	var wg sync.WaitGroup
	wg.Go(func() { one(a, b) })
	one(b, a)
	wg.Wait()
	a.Close()
	b.Close()
}

// ---- the server's side: connections through an exit ----

// exitNode is an exit as the server uses it. Another country is far away, so
// it keeps a few connections to the exit open and authenticated ahead of
// need: without them each connection a page makes would wait two more round
// trips for TCP and TLS to the exit before the exit had even been asked.
type exitNode struct {
	*nodeClient

	mu   sync.Mutex
	warm []net.Conn
	open int // warm, or being opened to be
}

const (
	// exitWarm is how many: Chrome opens up to six at once to one host.
	exitWarm = 6
	// exitWarmFor is how long one waits to be used. Under the 30 seconds a
	// node gives a connection to send its first request.
	exitWarmFor = 20 * time.Second
)

func (e *exitNode) dialNode(ctx context.Context) (net.Conn, error) {
	host := e.base.Host
	if e.base.Port() == "" {
		host = net.JoinHostPort(e.base.Hostname(), "443")
	}
	raw, err := e.transport.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	cfg := e.transport.TLSClientConfig.Clone()
	cfg.ServerName = e.base.Hostname()
	c := tls.Client(raw, cfg)
	if err := c.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return c, nil
}

// fill opens warm connections until there are exitWarm of them. It is called
// as they are taken, so an exit nobody uses holds none.
func (e *exitNode) fill() {
	e.mu.Lock()
	n := exitWarm - e.open
	e.open = exitWarm
	e.mu.Unlock()
	for range n {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			c, err := e.dialNode(ctx)
			e.mu.Lock()
			defer e.mu.Unlock()
			if err != nil {
				e.open-- // the connection that needs it will say what is wrong
				return
			}
			e.warm = append(e.warm, c)
			time.AfterFunc(exitWarmFor, func() { e.expire(c) })
		}()
	}
}

// expire closes a warm connection that nothing took.
func (e *exitNode) expire(c net.Conn) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, w := range e.warm {
		if w == c {
			e.warm = append(e.warm[:i], e.warm[i+1:]...)
			e.open--
			c.Close()
			return
		}
	}
}

// take is the oldest warm connection, or nil.
func (e *exitNode) take() net.Conn {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.warm) == 0 {
		return nil
	}
	c := e.warm[0]
	e.warm = e.warm[1:]
	e.open--
	return c
}

// exitRefusal is the exit's own answer that it could not, or would not,
// connect to a site.
type exitRefusal struct {
	code int
	msg  string
}

func (e *exitRefusal) Error() string { return e.msg }

// dial is a connection to addr, "host:port", made by the exit.
func (e *exitNode) dial(ctx context.Context, addr string) (net.Conn, error) {
	if c := e.take(); c != nil {
		go e.fill()
		out, err := connectThrough(ctx, c, addr)
		var refused *exitRefusal
		if err == nil || errors.As(err, &refused) || ctx.Err() != nil {
			return out, err
		}
		// A connection opened earlier may have died since; a new one says
		// whether the exit is really gone.
	} else {
		go e.fill()
	}
	c, err := e.dialNode(ctx)
	if err != nil {
		return nil, err
	}
	return connectThrough(ctx, c, addr)
}

// connectThrough asks the exit at the other end of c for a connection to
// addr, and is that connection. It closes c if there is none.
func connectThrough(ctx context.Context, c net.Conn, addr string) (_ net.Conn, err error) {
	stop := context.AfterFunc(ctx, func() { c.SetDeadline(time.Unix(1, 0)) })
	defer func() {
		if !stop() && err == nil {
			err = ctx.Err() // its deadline has been set, or is about to be
		}
		if err != nil {
			c.Close()
		}
	}()
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", addr, addr); err != nil {
		return nil, err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return nil, &exitRefusal{resp.StatusCode, e.Error}
	}
	return &bufferedConn{Conn: c, r: br}, nil
}

// ---- the server's side: one session's proxy ----

// exitProxy is the SOCKS5 proxy (RFC 1928) one session's Chrome connects to.
type exitProxy struct {
	exit *exitNode
	ln   net.Listener

	mu     sync.Mutex
	conns  map[net.Conn]bool
	closed bool
	failed string // the last connection that could not be made, and why
}

func startExitProxy(e *exitNode) (*exitProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &exitProxy{exit: e, ln: ln, conns: map[net.Conn]bool{}}
	go func() {
		for {
			c, err := ln.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				// Out of descriptors, say. It passes, and Chrome has no
				// other way out than this listener.
				logf("exit %s: accept: %v", e.name, err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
			go p.serve(c)
		}
	}()
	return p, nil
}

// flags make the proxy Chrome's only way out (see the top of this file).
func (p *exitProxy) flags() []string {
	return []string{
		"--proxy-server=socks5://" + p.ln.Addr().String(),
		// "Not even loopback": the exit then refuses it.
		"--proxy-bypass-list=<-loopback>",
		"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1",
		"--webrtc-ip-handling-policy=disable_non_proxied_udp",
	}
}

// track adds a connection to those close ends; false if it already has.
func (p *exitProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		c.Close()
		return false
	}
	p.conns[c] = true
	return true
}

func (p *exitProxy) untrack(c net.Conn) {
	c.Close()
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

func (p *exitProxy) close() {
	p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for c := range p.conns {
		c.Close()
	}
}

// SOCKS5 reply codes.
const (
	socksOK          = 0
	socksNotAllowed  = 2
	socksUnreachable = 4
	socksBadCommand  = 7
)

func (p *exitProxy) serve(c net.Conn) {
	if !p.track(c) {
		return
	}
	defer p.untrack(c)
	reply := func(code byte) error {
		_, err := c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
		return err
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	addr, err := readSocksRequest(c)
	if err != nil {
		if errors.Is(err, errSocksCommand) {
			reply(socksBadCommand)
		}
		return
	}
	c.SetDeadline(time.Time{})
	ctx, cancel := context.WithTimeout(context.Background(), exitDialTimeout+10*time.Second)
	site, err := p.exit.dial(ctx, addr)
	cancel()
	if err != nil {
		p.mu.Lock()
		p.failed = fmt.Sprintf("connecting to %s: %v", addr, err)
		p.mu.Unlock()
		var refused *exitRefusal
		if errors.As(err, &refused) && refused.code == http.StatusForbidden {
			reply(socksNotAllowed)
		} else {
			reply(socksUnreachable)
		}
		return
	}
	if !p.track(site) {
		return
	}
	defer p.untrack(site)
	if reply(socksOK) == nil {
		splice(c, site)
	}
}

var errSocksCommand = errors.New("only SOCKS5 CONNECT is served")

// readSocksRequest reads a client's greeting and its request, and returns
// the "host:port" it asks for: a name as a name, for the exit to look up.
func readSocksRequest(c io.ReadWriter) (string, error) {
	var b [256]byte
	if _, err := io.ReadFull(c, b[:2]); err != nil {
		return "", err
	}
	if b[0] != 5 {
		return "", fmt.Errorf("SOCKS version %d", b[0])
	}
	if _, err := io.ReadFull(c, b[:b[1]]); err != nil {
		return "", err
	}
	if _, err := c.Write([]byte{5, 0}); err != nil { // no authentication: it is on loopback
		return "", err
	}
	if _, err := io.ReadFull(c, b[:4]); err != nil {
		return "", err
	}
	if b[0] != 5 || b[1] != 1 {
		return "", errSocksCommand
	}
	var host string
	switch b[3] {
	case 1, 4:
		n := 4
		if b[3] == 4 {
			n = 16
		}
		if _, err := io.ReadFull(c, b[:n]); err != nil {
			return "", err
		}
		host = net.IP(b[:n]).String()
	case 3:
		if _, err := io.ReadFull(c, b[:1]); err != nil {
			return "", err
		}
		n := b[0]
		if _, err := io.ReadFull(c, b[:n]); err != nil {
			return "", err
		}
		host = string(b[:n])
		// It goes into a request line.
		if host == "" || strings.ContainsFunc(host, func(r rune) bool { return r <= ' ' || r >= 0x7f || r == '/' }) {
			return "", fmt.Errorf("host name %q", host)
		}
	default:
		return "", fmt.Errorf("SOCKS address type %d", b[3])
	}
	if _, err := io.ReadFull(c, b[:2]); err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(b[:2])))), nil
}

// explain adds why the exit could not reach a site to the error Chrome gives
// for it, which says only that its proxy failed.
func (p *exitProxy) explain(err error) error {
	if p == nil || err == nil || !strings.Contains(err.Error(), "ERR_SOCKS_") {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failed == "" {
		return err
	}
	return fmt.Errorf("%w (exit %s: %s)", err, p.exit.name, p.failed)
}

// ---- choosing one ----

func (m *manager) exitNames() []string {
	names := make([]string, 0, len(m.cfg.Exits))
	for _, e := range m.cfg.Exits {
		names = append(names, e.name)
	}
	return names
}

// exit is the exit of that name, having asked it whether it is one.
func (m *manager) exit(ctx context.Context, name string) (*exitNode, *exitInfo, error) {
	for _, e := range m.cfg.Exits {
		if e.name != name {
			continue
		}
		info, err := e.getInfo(ctx, 0)
		if err != nil {
			return nil, nil, fmt.Errorf("exit %w; nothing is loaded without it -- start a session with no exit if where the traffic comes from does not matter", err)
		}
		if info.Exit == nil {
			return nil, nil, fmt.Errorf("exit %s: the node there (chromemcp %s) is not an exit; it needs -exit", name, info.Version)
		}
		return e, info.Exit, nil
	}
	if len(m.cfg.Exits) == 0 {
		return nil, nil, fmt.Errorf("exit %q: this server has no exits", name)
	}
	return nil, nil, fmt.Errorf("exit %q: want one of %s", name, strings.Join(m.exitNames(), ", "))
}
