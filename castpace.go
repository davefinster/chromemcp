package main

// How fast the screencast view (castview.go) is sent pictures. Chrome makes
// them as fast as the page changes, sixty a second while it scrolls and well
// over 100 KB each, and a link that cannot carry that does not say so: the
// sockets between here and the viewer -- this one, the tailnet's, the edge's
// -- take megabytes before a write waits. Everything sent after that arrives
// late by however long they take to drain, and it is all in one line: the
// click's result, the tab list and the new tab's first picture stand behind
// seconds of pictures nobody needs any more.
//
// So the viewer acknowledges each picture as it draws it, only so many may
// be on their way at once, and of those that wait only the newest is kept.
// How many adapts to the link: one that is far away but wide needs several
// on the way to look smooth, and a narrow one is quickest with a single one.

import (
	"context"
	"encoding/binary"
	"math"
	"sync"
	"time"
)

const (
	castWindowStart = 2
	castWindowMax   = 32
	// A picture that takes longer than the link's quickest by as much again
	// has waited in a queue: pictures differ in size, and a far link's
	// timings vary more. These are the least and the most that may be. The
	// most is for a narrow link, whose quickest is mostly a picture's own
	// time on it: twice that is one picture waiting behind another.
	castSlackMin = 100 * time.Millisecond
	castSlackMax = 250 * time.Millisecond
	// A packet lost on a far link holds up every picture behind it for a
	// round trip or two, and that is over by itself. A queue is not: only
	// when no picture has been on time for twice the quickest, within
	// these, is the window too wide.
	castLateMin = 100 * time.Millisecond
	castLateMax = 500 * time.Millisecond
	// castBaseAge is how long a quickest time is believed. The path can
	// change under a view, to a slower one that is no queue at all.
	castBaseAge = 15 * time.Second
)

// castFrame is one picture of the page.
type castFrame struct {
	jpeg []byte
	w, h float64 // the page's CSS pixels it shows (frameSize)
}

// castHeader is what comes before the JPEG in a binary frame message: the
// frame's number, which the viewer acknowledges, and the size, as big-endian
// uint32, float32, float32.
const castHeader = 12

func (f *castFrame) message(seq uint32) []byte {
	b := make([]byte, castHeader, castHeader+len(f.jpeg))
	binary.BigEndian.PutUint32(b[0:], seq)
	binary.BigEndian.PutUint32(b[4:], math.Float32bits(float32(f.w)))
	binary.BigEndian.PutUint32(b[8:], math.Float32bits(float32(f.h)))
	return append(b, f.jpeg...)
}

// castPacer holds the newest picture until the viewer should have it.
type castPacer struct {
	// acks says the viewer acknowledges. One that does not -- the page of
	// a view opened before this, which a client may keep -- is sent the
	// newest picture whenever the last one's write is done.
	acks bool
	wake chan struct{}

	mu     sync.Mutex
	next   *castFrame
	seq    uint32 // the last one sent
	sent   []castSent
	window int
	// turned is the last picture sent when the window last changed, and
	// shrunk when it last shrank: only what is sent after it tells how the
	// new window does. A queue is answered even in a window just widened.
	turned, shrunk uint32
	// base is the quickest send-to-acknowledgement of this castBaseAge,
	// older the one before's.
	base, older time.Duration
	baseSince   time.Time
	// good is when a picture was last on time.
	good time.Time
	// held says a picture has had to wait since the window last changed. It
	// may have been behind a lost packet, where a wider window would have
	// kept the link busy, so it counts once pictures are on time again.
	held bool
}

type castSent struct {
	seq uint32
	at  time.Time
}

func newCastPacer(acks bool) *castPacer {
	return &castPacer{acks: acks, wake: make(chan struct{}, 1), window: castWindowStart}
}

func (p *castPacer) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// offer gives the pacer the page's newest picture, in place of one that is
// still waiting.
func (p *castPacer) offer(f *castFrame) {
	p.mu.Lock()
	p.next = f
	p.mu.Unlock()
	p.signal()
}

// clear forgets the picture that is waiting: it is of a tab the viewer has
// left.
func (p *castPacer) clear() {
	p.mu.Lock()
	p.next = nil
	p.mu.Unlock()
}

// take is the picture to send now and its number, or nil when there is none
// or enough are on their way.
func (p *castPacer) take(now time.Time) (*castFrame, uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.next == nil || (p.acks && len(p.sent) >= p.window) {
		return nil, 0
	}
	f := p.next
	p.next = nil
	p.seq++
	if p.acks {
		p.sent = append(p.sent, castSent{p.seq, now})
	}
	return f, p.seq
}

// ack is the viewer having drawn picture seq, or passed over it for a newer
// one: it and all before it have arrived.
func (p *castPacer) ack(seq uint32, now time.Time) {
	p.mu.Lock()
	n := 0
	for n < len(p.sent) && p.sent[n].seq <= seq {
		n++
	}
	if n == 0 || p.sent[n-1].seq != seq {
		p.mu.Unlock()
		return // not one that is on its way
	}
	took := now.Sub(p.sent[n-1].at)
	full := len(p.sent) >= p.window
	p.sent = append(p.sent[:0], p.sent[n:]...)
	p.adapt(seq, took, full && p.next != nil, now)
	p.mu.Unlock()
	p.signal()
}

// adapt widens the window while a picture is being held back by it and
// nothing queues, and halves it once the link shows a queue. p.mu is held.
func (p *castPacer) adapt(seq uint32, took time.Duration, held bool, now time.Time) {
	if now.Sub(p.baseSince) > castBaseAge {
		p.older, p.base, p.baseSince = p.base, 0, now
	}
	if p.base == 0 || took < p.base {
		p.base = took
	}
	base := p.base
	if p.older > 0 && p.older < base {
		base = p.older
	}
	p.held = p.held || held
	if took > base+min(max(base, castSlackMin), castSlackMax) {
		if now.Sub(p.good) >= min(max(2*base, castLateMin), castLateMax) && p.window > 1 && seq > p.shrunk {
			p.window /= 2
			p.turned, p.shrunk, p.held = p.seq, p.seq, false
		}
		return
	}
	p.good = now
	if p.held && seq > p.turned && p.window < castWindowMax {
		p.window++
		p.held = false
		p.turned = p.seq + 1 // the next one goes in an old one's place; the one after fills the new
	}
}

// run sends pictures with write as the pacer lets them go, until the
// context or the connection ends.
func (p *castPacer) run(ctx context.Context, write func(f *castFrame, seq uint32) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
		}
		for {
			f, seq := p.take(time.Now())
			if f == nil {
				break
			}
			if write(f, seq) != nil {
				return
			}
		}
	}
}
