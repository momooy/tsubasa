// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package relay

// A client at rest: for a program on a phone whose screen is off (SetResting,
// Check).
//
// A client that is up has a dozen loops, each with a clock of its own: every
// 25 ms the FEC looks for a generation to close, four times a second or a
// hundred the paths are looked at, every second the ports, the way out and the
// ends of the reads. That is nothing to a computer, and it is what keeps a
// phone's processor from sleeping while nothing whatever goes through the
// tunnel. And every keepalive wakes the radio, which then stays up for
// seconds.
//
// At rest a loop that has nothing to do waits for something to do, and not for
// a clock: a packet of the application's either way wakes them all, and they
// run as ever until restSettle after the last one. What is left is one beat,
// a little under a minute apart: the way out is looked at, every path is
// asked, and the streams are pinged, together, so that the radio wakes once.
// The server lets a session go after two minutes without a word (Config.idle),
// and a stream connection too (streamIdle), so one beat may be lost.
//
// Nothing is disconnected, and the server knows nothing of it.

import (
	"context"
	"errors"
	mrand "math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AFK-in-RL/tsubasa/link"
)

// Variables for the tests, which cannot wait as a phone can.
var (
	// restBeat is the longest time between two beats at rest; each is drawn
	// from the last fifth of it, so as not to be a beat on the wire.
	restBeat = 55 * time.Second
	// restRead is how long a read of the wire waits at rest. What has to end
	// it sooner -- another session, the client's end -- does so by itself.
	restRead = 10 * time.Minute
	// goneAfter is the silence after which Check takes it that the server has
	// let the session go, and makes a new one without waiting to be told.
	goneAfter = 110 * time.Second
	// streamsGoneAfter is the same for the stream connection. The server's
	// ended by then: what is opened on this end's would go nowhere.
	streamsGoneAfter = streamIdle
)

const (
	// restSettle is how long after the last packet of the application's the
	// loops go on by their clocks. The FEC's own, by far the fastest, has less
	// to finish: a generation closed one flush after its last packet, and the
	// repairs asked for what is missing of it.
	restSettle    = 3 * time.Second
	restSettleFEC = time.Second
	// freshFor is how lately something must have come for Check to ask nothing.
	freshFor = 2 * time.Second
	// checkTries is how many handshakes Check makes before it leaves the
	// matter to the next beat, the next Check, or whoever finds the silence.
	checkTries = 3
	// aStreams is the least a stream's packet has in it to count as something
	// of the application's: a ping is smaller, and the answer to one.
	aStreams = 100
	// hurryAfter is how long a handshake under way is left to it when Check
	// is called.
	hurryAfter = 300 * time.Millisecond
)

var errHurried = errors.New("relay: the handshake was given up for another")

// resting is what a client's loops share for it.
type resting struct {
	on     atomic.Bool
	up     atomic.Bool  // the client's loops run
	parked atomic.Int32 // loops that wait
	moved  atomic.Int64 // when anything of the application's last crossed, by the wall clock
	data   atomic.Int64 // and when a packet did, which is the FEC's business, as a stream's is not
	heard  atomic.Int64 // when anything of the server's last came, by the wall clock
	gaveUp atomic.Int64 // when a silent session's server last did not answer, at rest
	checks atomic.Int64 // Checks begun: one that finds a later one leaves it to it
	turns  atomic.Int64 // turns of the loops, for the tests

	mu   sync.Mutex
	stir chan struct{} // closed when there may be something to do

	dials map[wireConn]time.Time // the handshakes under way, and since when

	pace     chan struct{} // the keepalive's timer is to be set anew
	paceOnce sync.Once
}

// dialing notes a handshake begun on w, for hurry. over ends that, and says
// whether hurry has closed w meanwhile.
func (r *resting) dialing(w wireConn) (over func() (hurried bool)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dials == nil {
		r.dials = make(map[wireConn]time.Time)
	}
	r.dials[w] = time.Now()
	return func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		_, there := r.dials[w]
		delete(r.dials, w)
		return !there
	}
}

// hurry ends the handshakes under way that should have been answered by now.
// Each waits twice as long before it asks again as the time before, on the
// socket it began with: one begun before the network came back can be seconds
// from its next try, or on an address that is gone, and keeps others from the
// session meanwhile (hsMu).
func (r *resting) hurry(after time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for w, since := range r.dials {
		if time.Since(since) >= after {
			delete(r.dials, w)
			_ = w.Close()
		}
	}
}

// changed is a channel closed the next time wake is called.
func (r *resting) changed() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stir == nil {
		r.stir = make(chan struct{})
	}
	return r.stir
}

// wake has every loop that waits look again.
func (r *resting) wake() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stir != nil {
		close(r.stir)
		r.stir = nil
	}
}

// crossed notes something of the application's, either way: a packet, or, where
// data is false, a piece of a stream.
func (r *resting) crossed(now time.Time, data bool) {
	r.moved.Store(now.UnixNano())
	if data {
		r.data.Store(now.UnixNano())
	}
	if r.parked.Load() > 0 {
		r.wake()
	}
}

// still says whether at is d ago.
func still(at *atomic.Int64, d time.Duration) bool {
	since := time.Now().UnixNano() - at.Load()
	return since < 0 || since >= int64(d) // less than nothing: the wall clock was set back
}

func (r *resting) repace() chan struct{} {
	r.paceOnce.Do(func() { r.pace = make(chan struct{}, 1) })
	return r.pace
}

// doze holds a loop for as long as the client rests, last (rest.moved or
// rest.data) is settle ago, and owed (nil: nothing ever is) says that nothing waits to be done.
// It returns at once when the client does not rest. It reports whether the
// loop was held: what it took of the clock before is old then.
func (c *Client) doze(ctx context.Context, last *atomic.Int64, settle time.Duration, owed func() bool) (held bool) {
	r := &c.rest
	r.turns.Add(1)
	for r.on.Load() && ctx.Err() == nil {
		// Said before it is looked at: what comes after the look finds a loop
		// to wake.
		stir := r.changed()
		r.parked.Add(1)
		if !r.on.Load() || !still(last, settle) || owed != nil && owed() {
			r.parked.Add(-1)
			return held
		}
		held = true
		select {
		case <-ctx.Done():
		case <-stir:
		}
		r.parked.Add(-1)
	}
	return held
}

// currentWire is the session as it is now.
func (c *Client) currentWire() (wireConn, *link.Link) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tun, c.link
}

// stayAwake holds a caller for as long as the client rests.
func (c *Client) stayAwake(ctx context.Context) {
	for c.rest.on.Load() && ctx.Err() == nil {
		stir := c.rest.changed()
		if !c.rest.on.Load() {
			return
		}
		select {
		case <-ctx.Done():
		case <-stir:
		}
	}
}

// readFor is how long the next read of the wire waits.
func (c *Client) readFor() time.Duration {
	if c.rest.on.Load() && still(&c.rest.moved, restSettle) {
		return restRead
	}
	return time.Second
}

// answersAwaited is what keeps the loop that asks and tells going at rest: a
// question or a report waits, or the session has been found silent and nobody
// has lately tried to make another.
func (c *Client) answersAwaited() bool {
	_, l := c.currentWire()
	if l == nil {
		return false
	}
	if l.Silent() {
		return !c.gaveUpLately() // whatever else waits: nobody hears it
	}
	return l.Asking() || l.Due()
}

// gaveUpLately says whether, at rest, the server of a silent session has been
// tried since about the last beat. Awake it is tried on and on; at night, in
// a place with no network, that would be a handshake a second until morning.
func (c *Client) gaveUpLately() bool {
	at := c.rest.gaveUp.Load()
	return c.rest.on.Load() && at != 0 && time.Since(time.Unix(0, at)) < restBeat*3/4
}

// SetResting has the client rest, or go on as ever. At rest it does nothing
// by the clock but ask the server, a little less than once a minute, and it
// stays connected: what arrives is delivered as it comes, and what is sent
// goes at once. What a carrier's address translator forgets sooner than that,
// though, arrives only with the next beat.
//
// It may be called at any time, before Start as well.
func (c *Client) SetResting(on bool) {
	if c.rest.on.Swap(on) == on {
		return
	}
	c.rest.gaveUp.Store(0)
	c.streamMu.Lock()
	if c.streams != nil {
		c.streams.conn.SetKeepalive(c.streamBeat())
	}
	c.streamMu.Unlock()
	select {
	case c.rest.repace() <- struct{}{}:
	default:
	}
	c.rest.wake()
}

// streamBeat is how often the stream connection pings by itself: never at
// rest, when the beat does it (beat).
func (c *Client) streamBeat() time.Duration {
	if c.rest.on.Load() && c.keepalive > 0 {
		return 0
	}
	return streamKeepalive
}

// nextBeat is how long the keepalive waits: the interval it was given, or, at
// rest, restBeat where that is longer.
func (c *Client) nextBeat() time.Duration {
	if !c.rest.on.Load() || c.keepalive >= restBeat {
		return jittered(c.keepalive)
	}
	return restBeat*4/5 + time.Duration(mrand.Int64N(int64(restBeat/5)))
}

// beat is what is done at rest, each time, all of it at once.
func (c *Client) beat() {
	if _, err := c.cfg.wayOut(c.currentServer()); err != nil {
		return // no network: nothing could go
	}
	if c.leftBehind() {
		return
	}
	tun, l := c.currentWire()
	if tun == nil || l == nil {
		return
	}
	// A phone that slept slept through its timers too: they do not count that
	// time, and the server does.
	if c.unheardFor() >= goneAfter {
		c.startCheck(1)
		return
	}
	for _, q := range l.Ask() {
		_, _ = tun.Write(q)
	}
	c.askedOnce.Do(func() { close(c.asked) }) // somebody has to see whether it is answered
	if c.StreamsOpen() > 0 {
		c.pingStreams()
	}
	c.rest.wake()
}

func (c *Client) pingStreams() {
	c.streamMu.Lock()
	cs := c.streams
	c.streamMu.Unlock()
	if cs != nil {
		cs.conn.Ping()
	}
}

// unheardFor is how long nothing has come from the server, by the wall clock:
// Go's timers and its own differences of times stand still while a phone
// sleeps.
func (c *Client) unheardFor() time.Duration {
	at := c.rest.heard.Load()
	if at == 0 {
		return 0
	}
	return max(time.Duration(time.Now().UnixNano()-at), 0)
}

// leftBehind makes a new session where the way to the server leaves from
// another address than the session's, and says whether it did.
func (c *Client) leftBehind() bool {
	c.mu.Lock()
	was := c.wayOut
	c.mu.Unlock()
	server := c.currentServer()
	now, err := c.cfg.wayOut(server)
	if err != nil || was == nil || now.Equal(was) {
		return false // no way out at all just now, or the same one
	}
	c.cfg.logf("the way to %v left from %v and leaves from %v now: a new session", server, was, now)
	c.reconnect()
	return true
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
	c.rest.gaveUp.Store(0)
	c.mu.Lock()
	took := c.madeIn[c.serverIdx]
	c.mu.Unlock()
	c.rest.hurry(max(2*took, hurryAfter))
	c.rest.wake() // Start too, where it waits to try again
	c.startCheck(checkTries)
}

func (c *Client) startCheck(tries int) {
	if c.rest.up.Load() { // else Start is still at it
		go c.check(c.rest.checks.Add(1), tries)
	}
}

// check is the n-th Check, with so many handshakes to try.
func (c *Client) check(n int64, tries int) {
	tun, l := c.currentWire()
	if tun == nil || l == nil {
		return // not up yet: Start is at it
	}
	c.lifecycleMu.Lock()
	over := c.wireDone
	c.lifecycleMu.Unlock()

	silent := c.unheardFor()
	if silent >= streamsGoneAfter {
		c.closeStreams()
	}
	if c.leftBehind() {
		return
	}
	if silent < freshFor {
		return
	}
	before := c.rest.heard.Load()
	carries := func() bool { // it does, or there is another in its place
		_, cur := c.currentWire()
		return c.rest.heard.Load() != before || cur != l
	}
	for _, q := range l.Ask() {
		_, _ = tun.Write(q)
	}
	c.askedOnce.Do(func() { close(c.asked) }) // somebody has to ask again
	c.rest.wake()

	if silent < goneAfter {
		for end := time.Now().Add(min(max(l.AnswerTime(), 100*time.Millisecond), time.Second)); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if carries() {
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
		if carries() || try > 0 && c.rest.checks.Load() != n {
			return // or a later Check goes on with it
		}
		began := time.Now()
		c.mu.Lock()
		idx := c.serverIdx
		c.mu.Unlock()
		d := c.dialServer(idx)
		if d.err == nil {
			c.takeUp(d, l, carries, over, silent)
			return
		}
		select { // with no network yet the dial failed at once
		case <-over:
			return
		case <-time.After(500*time.Millisecond - time.Since(began)):
		}
	}
	c.rest.gaveUp.Store(time.Now().UnixNano())
}

// takeUp makes d the session in place of l, unless l carries after all, or the
// client has ended.
func (c *Client) takeUp(d dialed, l *link.Link, carries func() bool, over <-chan struct{}, silent time.Duration) {
	c.hsMu.Lock()
	defer c.hsMu.Unlock()
	select {
	case <-over:
		d.tun.Close()
		return
	default:
	}
	if carries() {
		d.tun.Close()
		return
	}
	c.cfg.logf("session %d: nothing heard for %v: a new one", l.ID(), silent.Round(time.Second))
	c.install(d)
}
