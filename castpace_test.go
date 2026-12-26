package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// simulateCast runs the pacer for twenty seconds of a page that changes
// sixty times a second, over a link of one-way delay d and rate bytes/s that
// buffers without limit. Every lossy-th picture, if that is not 0, loses a
// packet: it, and what comes behind it, waits for a round trip more. It
// returns the pictures a second that arrive and how old the oldest of them
// is on arrival, once the first five seconds are over.
func simulateCast(p *castPacer, d time.Duration, rate, size, lossy int) (fps float64, oldest time.Duration) {
	const step, warm, end = time.Millisecond, 5 * time.Second, 20 * time.Second
	type event struct {
		at  time.Time
		seq uint32
	}
	t0 := time.Unix(1000, 0)
	made := map[*castFrame]time.Time{}
	free, nextFrame, inOrder := t0, t0, t0
	var acks []event
	n := 0
	for now := t0; now.Before(t0.Add(end)); now = now.Add(step) {
		if !now.Before(nextFrame) {
			f := &castFrame{}
			made[f] = now
			p.offer(f)
			nextFrame = nextFrame.Add(time.Second / 60)
		}
		for len(acks) > 0 && !acks[0].at.After(now) {
			p.ack(acks[0].seq, now)
			acks = acks[1:]
		}
		for {
			f, seq := p.take(now)
			if f == nil {
				break
			}
			if free.Before(now) {
				free = now
			}
			free = free.Add(time.Duration(size) * time.Second / time.Duration(rate))
			arrives := free.Add(d)
			if lossy > 0 && int(seq)%lossy == 0 {
				arrives = arrives.Add(2 * d)
			}
			if arrives.Before(inOrder) {
				arrives = inOrder
			}
			inOrder = arrives
			acks = append(acks, event{arrives.Add(d), seq})
			if arrives.After(t0.Add(warm)) && arrives.Before(t0.Add(end)) {
				n++
				oldest = max(oldest, arrives.Sub(made[f]))
			}
		}
	}
	return float64(n) / (end - warm).Seconds(), oldest
}

// The pacer keeps a far, wide link busy and a narrow one short: what arrives
// is never much older than the link makes it.
func TestCastPacerLinks(t *testing.T) {
	const kB, Mbit = 1000, 1000 * 1000 / 8
	for _, tc := range []struct {
		name   string
		d      time.Duration
		rate   int
		size   int
		lossy  int
		fps    float64       // at least
		oldest time.Duration // at most
	}{
		{"far and wide", 85 * time.Millisecond, 70 * Mbit, 150 * kB, 0, 25, 350 * time.Millisecond},
		{"far, wide, lossy", 76 * time.Millisecond, 100 * Mbit, 150 * kB, 20, 45, 400 * time.Millisecond},
		{"far, 10 Mbit/s", 85 * time.Millisecond, 10 * Mbit, 150 * kB, 0, 4, 700 * time.Millisecond},
		{"far, 1 Mbit/s", 85 * time.Millisecond, 1 * Mbit, 150 * kB, 0, 0.6, 3 * time.Second},
		{"near", 5 * time.Millisecond, 100 * Mbit, 150 * kB, 0, 45, 150 * time.Millisecond},
	} {
		fps, oldest := simulateCast(newCastPacer(true), tc.d, tc.rate, tc.size, tc.lossy)
		_, before := simulateCast(newCastPacer(false), tc.d, tc.rate, tc.size, tc.lossy)
		t.Logf("%-16s %5.1f pictures/s, at most %4d ms old (sent as they come: %d ms)", tc.name, fps, oldest.Milliseconds(), before.Milliseconds())
		if fps < tc.fps || oldest > tc.oldest {
			t.Errorf("%s: %.1f pictures/s, up to %v old; want at least %.1f, at most %v", tc.name, fps, oldest, tc.fps, tc.oldest)
		}
	}
}

// Of the pictures that wait only the newest is sent, the page's last one
// always is, and an acknowledgement of nothing changes nothing.
func TestCastPacerNewest(t *testing.T) {
	p, now := newCastPacer(true), time.Unix(1000, 0)
	last := &castFrame{}
	for i := 0; i < castWindowStart; i++ {
		p.offer(&castFrame{})
		if f, seq := p.take(now); f == nil || seq != uint32(i+1) {
			t.Fatalf("picture %d: %v, number %d", i+1, f, seq)
		}
	}
	for i := 0; i < 5; i++ {
		p.offer(last)
		last = &castFrame{}
	}
	p.offer(last)
	if f, _ := p.take(now); f != nil {
		t.Fatal("sent with the window full")
	}
	p.ack(99, now)
	if f, _ := p.take(now); f != nil {
		t.Fatal("an acknowledgement of a picture never sent let one go")
	}
	p.ack(2, now.Add(50*time.Millisecond)) // stands for the first as well
	if f, seq := p.take(now); f != last || seq != castWindowStart+1 {
		t.Fatalf("got %p as number %d, want the newest, %p", f, seq, last)
	}
	p.ack(1, now.Add(60*time.Millisecond)) // late, and already covered
	p.offer(&castFrame{})
	p.clear()
	if f, _ := p.take(now); f != nil {
		t.Fatal("sent a picture of a tab the viewer had left")
	}
}

const busyPage = `<!doctype html><title>Busy</title><style>body{margin:0}</style><canvas id="c" width="900" height="600"></canvas>
<script>const g = c.getContext('2d'); let n = 0;
(function f() { for (let y = 0; y < 600; y += 12) for (let x = 0; x < 900; x += 12) { g.fillStyle = 'hsl(' + (x * 7 + y * 13 + n * 31) % 360 + ' 90% ' + (30 + (x * y + n * 7) % 40) + '%)'; g.fillRect(x, y, 12, 12); } n++; requestAnimationFrame(f); })();</script>`

// Switching tabs from a page that never stops moving, by a viewer a long
// way off on a link that cannot carry it: the new tab shows within a second
// or so, not after everything the old one had queued.
func TestCastSwitchOverNarrowLink(t *testing.T) {
	mgr := testChrome(t)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/still" {
			w.Write([]byte(`<!doctype html><title>Still</title><body style="margin:0;background:#00ff00">`))
			return
		}
		w.Write([]byte(busyPage))
	}))
	defer site.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := mgr.start(ctx, startOptions{Device: nativeDevice})
	if err != nil {
		t.Fatal(err)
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
	vu, _ := url.Parse(views.URL)
	far := narrowProxy(t, vu.Host, 85*time.Millisecond, 1_000_000)

	for _, tc := range []struct {
		name, query string
		most        time.Duration // 0: reported only
	}{
		{"acknowledged", "?v=2", 1500 * time.Millisecond},
		{"an older page", "", 0},
	} {
		c, _, err := websocket.Dial(ctx, "ws://"+far+"/view/"+tok+"/cast.ws"+tc.query, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.SetReadLimit(16 << 20)
		send := func(m castIn) {
			b, _ := json.Marshal(m)
			if err := c.Write(ctx, websocket.MessageText, b); err != nil {
				t.Fatal(err)
			}
		}
		var tabs []castTab
		var pictures, size int
		// read takes in one message; green says it is a picture of the
		// still page.
		read := func() (green bool) {
			t.Helper()
			kind, data, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var m struct {
				T    string
				Data []byte
				Tabs []castTab
			}
			if kind == websocket.MessageBinary {
				m.Data = data[castHeader:]
				send(castIn{T: "ack", N: binary.BigEndian.Uint32(data)})
			} else if json.Unmarshal(data, &m); m.T == "tabs" {
				tabs = m.Tabs
			}
			if len(m.Data) == 0 {
				return false
			}
			pictures, size = pictures+1, size+len(m.Data)
			img, err := jpeg.Decode(bytes.NewReader(m.Data))
			if err != nil {
				t.Fatal(err)
			}
			r, g, b, _ := img.At(400, 300).RGBA()
			return r < 0x3000 && g > 0xd000 && b < 0x3000
		}
		switchTo := func(path string) {
			for _, x := range tabs {
				if x.URL == site.URL+path {
					send(castIn{T: "tab", ID: x.ID})
					return
				}
			}
			t.Fatalf("no tab at %q among %v", path, tabs)
		}
		if tc.query != "" { // the first round opens the still tab
			for len(tabs) == 0 {
				read()
			}
			send(castIn{T: "newtab"})
			for len(tabs) < 2 {
				read()
			}
			send(castIn{T: "nav", Action: "goto", URL: site.URL + "/still"})
			for !read() {
			}
		} else {
			for len(tabs) < 2 {
				read()
			}
		}
		switchTo("/")
		pictures, size = 0, 0
		watch := time.Now()
		for time.Since(watch) < 4*time.Second {
			read()
		}
		seen, avg := pictures, size/max(pictures, 1)
		start := time.Now()
		switchTo("/still")
		for !read() {
		}
		took := time.Since(start)
		t.Logf("%s: %d pictures of %d KB in 4 s, then the other tab after %d ms", tc.name, seen, avg/1000, took.Milliseconds())
		if tc.most > 0 && (took > tc.most || seen < 4) {
			t.Errorf("%s: the other tab showed after %v, want at most %v; %d pictures before it", tc.name, took, tc.most, seen)
		}
		c.CloseNow()
	}
}
