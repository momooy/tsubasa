// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package relay

// A client on a phone (SetResting, Check).
//
// A session with nothing to do is left alone (link.Alarm). What goes by a clock
// all the same is the keepalive, every 15 s or so, which wakes the radio for
// seconds each time; and, where the system does not say when the network
// changes, as Android does not to an application, a look at it every second,
// for which the processor may not sleep.
//
// While the phone's screen is off neither is worth that. At rest a client does
// nothing by the clock but one beat, a little under a minute apart: the way out
// is looked at, and the server is asked, and the streams of a server that does
// not count the session's keepalives are pinged with it, so that the radio
// wakes once. A server of before 313.05 lets a session go after two minutes
// without a word (Config.idle), and a stream connection too (streamIdle), so
// one beat may be lost.
//
// When the screen comes on, or the program is told of another network, Check
// sees to it that the session carries without waiting for the silence to be
// found. Nothing is disconnected by either, and the server knows nothing of it.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AFK-in-RL/tsubasa/crypto"
	"github.com/AFK-in-RL/tsubasa/link"
	"github.com/AFK-in-RL/tsubasa/news"
)

// Variables for the tests, which cannot wait as a phone can.
var (
	// restBeat is the longest time between two beats at rest; each is drawn
	// from the last fifth of it, so as not to be a beat on the wire.
	restBeat = 55 * time.Second
	// goneAfter is the silence after which Check takes it that a server that
	// does not wait for its clients (waitedFor) has let the session go, and
	// makes a new one without waiting to be told.
	goneAfter = 110 * time.Second
	// streamsGoneAfter is the same for the stream connection. The server's
	// ended by then: what is opened on this end's would go nowhere.
	streamsGoneAfter = streamIdle
)

const (
	// freshFor is how lately something must have come for Check to ask nothing.
	freshFor = 2 * time.Second
	// longFor is the silence after which what is on its way is sent again as
	// soon as the server answers, and does not wait for its own time.
	longFor = 10 * time.Second
	// checkTries is how many handshakes Check makes before it leaves the
	// matter to the next beat, the next Check, or whoever finds the silence.
	checkTries = 3
	// hurryAfter is how long a handshake under way is left to it when Check
	// is called.
	hurryAfter = 300 * time.Millisecond
)

var errHurried = errors.New("relay: the handshake was given up for another")

// phone is what a client keeps for that.
type phone struct {
	life   context.Context // the one Start was given: when it is done the client goes
	on     atomic.Bool     // at rest
	up     atomic.Bool     // the client's loops run
	stir   news.News       // it rests, or no longer, or Check was called
	checks atomic.Int64    // Checks begun: one that finds a later one leaves it to it
	gaveUp atomic.Int64    // when a silent session's server last made no other, unix nanoseconds
	turns  atomic.Int64    // turns of what goes by a clock, for the tests
	moving sync.Mutex      // leftBehind's

	mu    sync.Mutex
	dials map[*handshaking]struct{} // the handshakes under way
}

type handshaking struct {
	since time.Time
	cut   func()
}

// dialing notes a handshake begun, for hurry, which ends it by cut. over says
// that it is done, and whether hurry has ended it meanwhile.
func (p *phone) dialing(cut func()) (over func() (hurried bool)) {
	d := &handshaking{since: time.Now(), cut: cut}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dials == nil {
		p.dials = make(map[*handshaking]struct{})
	}
	p.dials[d] = struct{}{}
	return func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		_, there := p.dials[d]
		delete(p.dials, d)
		return !there
	}
}

// hurry ends the handshakes under way that should have been answered by now.
// Each waits twice as long before it asks again as the time before, on the
// socket it began with: one begun before the network came back can be seconds
// from its next try, or on an address that is gone, and keeps others from the
// session meanwhile (hsMu).
func (p *phone) hurry(after time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for d := range p.dials {
		if time.Since(d.since) >= after {
			delete(p.dials, d)
			d.cut()
		}
	}
}

// hold waits for as long as the client rests.
func (p *phone) hold(ctx context.Context) {
	p.turns.Add(1)
	for ctx.Err() == nil {
		stir := p.stir.Next()
		if !p.on.Load() {
			return
		}
		select {
		case <-ctx.Done():
		case <-stir:
		}
	}
}

// SetResting has the client rest, or go on as ever. At rest it does nothing by
// the clock but ask the server, a little less than once a minute, and it stays
// connected: what arrives is delivered as it comes, and what is sent goes at
// once. What a carrier's address translator forgets sooner than that, though,
// arrives only with the next beat. Under a look it keeps to that one's beat,
// and its flows end when nothing is open, as ever (rest.go).
//
// It may be called at any time, before Start as well.
func (c *Client) SetResting(on bool) {
	if c.phone.on.Swap(on) != on {
		c.phone.gaveUp.Store(0)
		c.phone.stir.Tell()
	}
}

// gaveUpLately says whether, at rest, the server of a silent session has been
// asked for another since about the last beat, and has made none. Awake it is
// asked on and on; at night, in a place with no network, that would be a
// handshake after the other until morning.
func (c *Client) gaveUpLately() bool {
	at := c.phone.gaveUp.Load()
	return c.phone.on.Load() && at != 0 && time.Since(time.Unix(0, at)) < restBeat*3/4
}

// waitsForNet waits for as long as that is so, before another flow is opened for a path whose own
// carries nothing any more (standBy): that is asked on and on as well, until one is answered.
func (c *Client) waitsForNet(ctx context.Context) {
	for ctx.Err() == nil {
		stir := c.phone.stir.Next()
		if !c.gaveUpLately() {
			return
		}
		select {
		case <-ctx.Done():
		case <-stir:
		case <-time.After(restBeat / 8):
		}
	}
}

// wanted is told that the application opens a connection. A dead path is asked less and less
// often, every 32 s in the end, and another session with it (tend): for a page that somebody
// waits for that is too long, when the server has come back meanwhile.
func (c *Client) wanted() {
	l := c.currentLink()
	if l == nil || !c.silent(l) || c.gaveUpLately() {
		return
	}
	select {
	case c.silence <- l:
	default: // it is being asked
	}
}

// maySay looks, before each beat, at whether there is anything to be asked: not
// without a network, where nothing could go, and not of a session that is over.
func (c *Client) maySay(l *link.Link) bool {
	if at := c.leftBehind(); at == noWay || at == anotherSession {
		return false
	}
	// A phone that slept slept through its timers too: they do not count that
	// time, and the server does.
	if !c.waitedFor(l) && c.unheardFor(l) >= goneAfter {
		c.startCheck(1)
		return false
	}
	return true
}

// pingStreams pings those of a server that does not take the session's word for
// them (streamBeat).
func (c *Client) pingStreams(l *link.Link) {
	if l.PeerAnnounced(crypto.CapBack) || c.StreamsOpen() == 0 {
		return
	}
	c.streamMu.Lock()
	cs := c.streams
	c.streamMu.Unlock()
	if cs != nil {
		cs.conn.Ping()
	}
}

// waitedFor says whether the server may still have the session of a client that
// was silent for as long as it liked: it is asked first then.
func (c *Client) waitedFor(l *link.Link) bool {
	return streamsWait(l) != streamIdle || c.cfg().lookQUIC() && l.PeerAnnounced(crypto.CapBack)
}

// unheardFor is how long nothing has come from the server, by the clock on the
// wall: Go's own differences of times stand still while a phone sleeps.
func (c *Client) unheardFor(l *link.Link) time.Duration {
	c.mu.Lock()
	at := c.lastHS
	c.mu.Unlock()
	if heard := l.HeardAt(); heard.After(at) {
		at = heard
	}
	return max(time.Now().Round(0).Sub(at.Round(0)), 0)
}

// Check sees to it that the session carries, for a program that comes back to
// the front, or has been told of another network. It returns at once. The
// server is asked; if it does not answer in an answer's time, or has not been
// heard for so long that it will have let the session go, a new one is made
// beside the old, and whichever carries first is the one that stays. Streams
// go on across it, unless their connection has been silent for so long that
// the far end of it is gone: they are ended then, for what opened them to open
// others at once, and not to wait on what will never come.
func (c *Client) Check() {
	c.phone.gaveUp.Store(0)
	c.mu.Lock()
	took := c.madeIn[c.serverIdx]
	c.mu.Unlock()
	c.phone.hurry(max(2*took, hurryAfter))
	c.phone.stir.Tell() // firstSession too, where it waits to try again
	c.startCheck(checkTries)
}

func (c *Client) startCheck(tries int) {
	if c.phone.up.Load() { // else Start is still at it
		go c.check(c.phone.checks.Add(1), tries)
	}
}

// check is the n-th Check, with so many handshakes to try.
func (c *Client) check(n int64, tries int) {
	c.mu.Lock()
	l, tun := c.link, c.tun
	c.mu.Unlock()
	over := c.WireClosed()
	if l == nil || c.cfg().further != nil { // a node's client asks by itself (keepNode)
		return
	}
	silent := c.unheardFor(l)
	if silent >= streamsGoneAfter && streamsWait(l) == streamIdle {
		c.dropStreams()
	}
	if at := c.leftBehind(); at == otherFlows || at == anotherSession || silent < freshFor {
		return
	}
	if c.mayRest(l) && c.resting() {
		return // its flows are over, and what is asked for next comes back by others
	}
	before := l.HeardAt()
	carries := func() bool { // it does, or there is another in its place
		return c.currentLink() != l || l.HeardAt().After(before)
	}
	answered := func() {
		if silent >= longFor && c.currentLink() == l {
			c.sendAgain()
		}
	}
	askAll(l, tun)
	if c.waitedFor(l) || silent < goneAfter {
		for end := time.Now().Add(min(max(l.AnswerTime(), 100*time.Millisecond), time.Second)); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if carries() {
				answered()
				return
			}
		}
	}
	for try := range tries {
		select {
		case <-over: // the client has ended in the meantime: no more sockets
			return
		default:
		}
		if carries() {
			answered()
			return
		}
		if try > 0 && c.phone.checks.Load() != n {
			return // a later Check goes on with it
		}
		began := time.Now()
		d := c.dialServer(c.cfg(), c.ActiveServer(), nil)
		if d.err == nil {
			c.takeUp(d, l, carries, silent)
			return
		}
		select { // with no network yet the dial failed at once
		case <-over:
			return
		case <-time.After(500*time.Millisecond - time.Since(began)):
		}
	}
	c.phone.gaveUp.Store(time.Now().UnixNano())
}

// takeUp makes d the session in place of l, unless l carries after all, or the
// client has ended (install), or goes by other settings now.
func (c *Client) takeUp(d dialed, l *link.Link, carries func() bool, silent time.Duration) {
	c.hsMu.Lock()
	defer c.hsMu.Unlock()
	if carries() || d.by != c.cfg() {
		_ = d.tun.Close()
		return
	}
	c.cfg().logf("session %d: nothing heard for %v: a new one", l.ID(), silent.Round(time.Second))
	c.install(d)
	if silent >= longFor {
		c.sendAgain()
	}
}

// dropStreams ends the stream connection, of which the server has nothing left
// to be told.
func (c *Client) dropStreams() {
	c.streamMu.Lock()
	cs := c.streams
	c.streams = nil
	c.streamMu.Unlock()
	if cs != nil {
		cs.conn.Drop()
	}
}
