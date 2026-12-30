// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package relay

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AFK-in-RL/tsubasa/crypto"
	"github.com/AFK-in-RL/tsubasa/link"
	"github.com/AFK-in-RL/tsubasa/sizing"
)

// chanApp is an application whose packets are channels'.
type chanApp struct {
	in, out chan []byte
	once    sync.Once
	wake    chan struct{}
}

func (a *chanApp) woken() chan struct{} {
	a.once.Do(func() { a.wake = make(chan struct{}, 1) })
	return a.wake
}

func (a *chanApp) ReadPacket() ([]byte, error) {
	select {
	case p := <-a.in:
		return p, nil
	case <-a.woken():
		return nil, errUpTimeout
	}
}

func (a *chanApp) WakeRead() {
	select {
	case a.woken() <- struct{}{}:
	default:
	}
}

func (a *chanApp) WritePacket(p []byte) error {
	a.out <- append([]byte(nil), p...)
	return nil
}

func (a *chanApp) Close() error { return nil }

// keepaliveAnswered says whether c's session has been answered: a report of
// what it sent has come, and no question waits.
func keepaliveAnswered(c *Client) bool {
	l := c.currentLink()
	if l == nil {
		return false
	}
	st := l.Paths()
	return len(st) > 0 && st[0].MinRTT > 0 && st[0].Asked == 0
}

// noNews is a system that does not say when its network changes, as Android's
// does not to an application.
func noNews(c *Client) func(context.Context) <-chan struct{} {
	return func(ctx context.Context) <-chan struct{} {
		ch := make(chan struct{}, 1)
		go func() {
			for ctx.Err() == nil {
				time.Sleep(20 * time.Millisecond)
				select {
				case ch <- struct{}{}:
				default:
				}
				c.phone.hold(ctx)
			}
		}()
		return ch
	}
}

// before313 is what a server of 310.30 does not announce.
const before313 = crypto.CapWaits | crypto.CapBack | crypto.Cap312 | crypto.CapTwoKeys | crypto.CapAlong | crypto.CapDatagramPacket | crypto.CapAnyCut | crypto.CapProbed | crypto.CapElsewhere | crypto.CapNamed |
	crypto.CapThirds | crypto.CapBrief | crypto.CapRuns | crypto.CapOutsiders | crypto.CapCredit

// restTap is a way to a server, as a carrier's address translator is one: it
// counts what goes each way, can carry nothing, and can forget its mappings.
type restTap struct {
	wire     *net.UDPConn
	server   *net.UDPAddr
	delay    time.Duration
	mute     atomic.Bool
	up, down atomic.Int64
	mu       sync.Mutex
	maps     map[string]*net.UDPConn
	srv      *Server
	clients  atomic.Int64 // sockets of the client's seen: one a handshake
	lastUp   atomic.Int64
	beats    atomic.Int64 // bursts up, a pause of 200 ms and more between them
}

func newRestTap(ctx context.Context, t *testing.T, server *net.UDPAddr, delay time.Duration) *restTap {
	tp := &restTap{wire: udpListen(t), server: server, delay: delay, maps: map[string]*net.UDPConn{}}
	context.AfterFunc(ctx, func() { tp.wire.Close(); tp.forget() })
	go func() {
		buf := make([]byte, maxDatagram)
		for {
			n, from, err := tp.wire.ReadFromUDP(buf)
			if err != nil {
				return
			}
			tp.up.Add(1)
			now := time.Now().UnixNano()
			if now-tp.lastUp.Swap(now) > int64(200*time.Millisecond) {
				tp.beats.Add(1)
			}
			if tp.mute.Load() {
				continue
			}
			tp.mu.Lock()
			up := tp.maps[from.String()]
			if up == nil {
				tp.clients.Add(1)
				if up, err = net.DialUDP("udp", nil, tp.server); err != nil {
					tp.mu.Unlock()
					continue
				}
				tp.maps[from.String()] = up
				go tp.back(up, from)
			}
			tp.mu.Unlock()
			pkt := append([]byte(nil), buf[:n]...)
			time.AfterFunc(tp.delay, func() { _, _ = up.Write(pkt) })
		}
	}()
	return tp
}

func (tp *restTap) back(up *net.UDPConn, client *net.UDPAddr) {
	b := make([]byte, maxDatagram)
	for {
		n, err := up.Read(b)
		if err != nil {
			return
		}
		if tp.mute.Load() {
			continue
		}
		tp.down.Add(1)
		pkt := append([]byte(nil), b[:n]...)
		time.AfterFunc(tp.delay, func() { _, _ = tp.wire.WriteToUDP(pkt, client) })
	}
}

func (tp *restTap) forget() {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	for k, up := range tp.maps {
		up.Close()
		delete(tp.maps, k)
	}
}

// restTimes has rest go by times a test can wait for.
func restTimes(t *testing.T, beat, gone, streamsGone time.Duration) {
	b, g, s := restBeat, goneAfter, streamsGoneAfter
	restBeat, goneAfter, streamsGoneAfter = beat, gone, streamsGone
	t.Cleanup(func() { restBeat, goneAfter, streamsGoneAfter = b, g, s })
}

// restPair is a client as yamabiko's proxy mode runs one, and a server with
// streams, whose every connection is an echo.
func restPair(t *testing.T, idle, delay time.Duration, without crypto.Caps) (*Client, *restTap, *chanApp) {
	t.Helper()
	return restPairBy(t, idle, delay, without, func(*Config) {})
}

// restPairBy is restPair with a client that goes by something else.
func restPairBy(t *testing.T, idle, delay time.Duration, without crypto.Caps, client func(*Config)) (*Client, *restTap, *chanApp) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cfg := Config{
		PSK: crypto.DerivePSK("a client at rest, test pre-shared key, long enough"), MaxWire: 1452, Policy: sizing.Auto,
		Idle: idle, FEC: FECConfig{Enabled: true, HARQ: true}, Reorder: true, Obfs: true, Calibrate: true,
	}
	conn := udpListen(t)
	scfg := cfg
	scfg.Calibrate, scfg.Streams, scfg.without = false, true, without
	srv := NewServer(conn, startEcho(ctx, t), scfg)
	srv.streamDial = func(context.Context, string) (net.Conn, error) {
		near, far := net.Pipe()
		go func() { _, _ = io.Copy(far, far); far.Close() }()
		return near, nil
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = srv.Run(ctx) }()
	tap := newRestTap(ctx, t, conn.LocalAddr().(*net.UDPAddr), delay)
	tap.srv = srv
	app := &chanApp{in: make(chan []byte, 64), out: make(chan []byte, 64)}
	client(&cfg)
	cli := NewPacketClient(app, []*net.UDPAddr{tap.wire.LocalAddr().(*net.UDPAddr)}, cfg, 300*time.Millisecond)
	set := *cli.cfg()
	set.changes = noNews(cli)
	cli.set.Store(&set)
	t.Cleanup(func() { cancel(); cli.Wait(); conn.Close(); <-served })
	if err := cli.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); !cfg.Rests && !keepaliveAnswered(cli) || !cli.StreamsAvailable(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the session did not come up")
		}
	}
	return cli, tap, app
}

func echoed(t *testing.T, app *chanApp, text string) time.Duration {
	t.Helper()
	began := time.Now()
	app.in <- []byte(text)
	select {
	case got := <-app.out:
		if string(got) != text {
			t.Fatalf("got %q for %q", got, text)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%q did not come back in 5 s", text)
	}
	return time.Since(began)
}

func streamEcho(c net.Conn, text string, within time.Duration) error {
	_ = c.SetDeadline(time.Now().Add(within))
	if _, err := c.Write([]byte(text)); err != nil {
		return err
	}
	got := make([]byte, len(text))
	if _, err := io.ReadFull(c, got); err != nil {
		return err
	}
	if !bytes.Equal(got, []byte(text)) {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// eachServer runs a test with a server of this version and with one that
// announces what one of 310.30 did.
func eachServer(t *testing.T, test func(t *testing.T, without crypto.Caps)) {
	t.Run("313", func(t *testing.T) { test(t, 0) })
	t.Run("310", func(t *testing.T) { test(t, before313) })
}

// At rest nothing runs by a clock and nothing goes on the wire but the beat;
// the session outlasts the server's patience; and what is sent, or comes, goes
// as fast as awake.
func TestAtRestOnlyTheBeat(t *testing.T) {
	restTimes(t, 700*time.Millisecond, time.Minute, time.Minute)
	eachServer(t, func(t *testing.T, without crypto.Caps) {
		cli, tap, app := restPair(t, 3*time.Second, 10*time.Millisecond, without)
		str, err := cli.OpenStream("192.0.2.1:443")
		if err != nil {
			t.Fatal(err)
		}
		if err := streamEcho(str, "one", 5*time.Second); err != nil {
			t.Fatal(err)
		}
		echoed(t, app, "awake")

		turns, up := cli.phone.turns.Load(), tap.up.Load()
		time.Sleep(time.Second)
		awakeTurns, awakeUp := cli.phone.turns.Load()-turns, tap.up.Load()-up

		cli.SetResting(true)
		time.Sleep(3 * time.Second) // what follows the last packets is over
		l := cli.currentLink()
		turns, up, beats, clients := cli.phone.turns.Load(), tap.up.Load(), tap.beats.Load(), tap.clients.Load()
		const watched = 7 * time.Second // more than twice what the server waits
		time.Sleep(watched)
		turns, up, beats = cli.phone.turns.Load()-turns, tap.up.Load()-up, tap.beats.Load()-beats
		t.Logf("awake: %d turns and %d datagrams a second; at rest, with a beat every 0.6 s: %.1f and %.1f, in %d bursts of %v",
			awakeTurns, awakeUp, float64(turns)/watched.Seconds(), float64(up)/watched.Seconds(), beats, watched)
		if beats < 8 || beats > 16 { // a slow machine splits one now and then
			t.Errorf("%d bursts of datagrams in %v at a beat of 560 to 700 ms", beats, watched)
		}
		if perBeat := float64(turns) / float64(beats); perBeat > 2.5 {
			t.Errorf("%.1f turns of the clocks for each beat", perBeat)
		}
		if perBeat := float64(up) / float64(beats); perBeat > 5 {
			t.Errorf("%.1f datagrams for each beat", perBeat)
		}
		if cli.currentLink() != l || tap.clients.Load() != clients {
			t.Error("another session was made meanwhile")
		}

		for range 5 {
			if d := echoed(t, app, "at rest"); d > 200*time.Millisecond {
				t.Errorf("a packet took %v at rest", d)
			}
		}
		began := time.Now()
		if err := streamEcho(str, "two", 5*time.Second); err != nil || time.Since(began) > 300*time.Millisecond {
			t.Errorf("the stream at rest: %v after %v", err, time.Since(began))
		}

		cli.SetResting(false)
		turns = cli.phone.turns.Load()
		time.Sleep(time.Second)
		if got := cli.phone.turns.Load() - turns; got < awakeTurns/2 {
			t.Errorf("%d turns a second awake again, %d before", got, awakeTurns)
		}
	})
}

// A translator that has forgotten the mapping keeps what the server sends from
// the client until the client sends: the beat does.
func TestAtRestTheBeatOpensTheWayBack(t *testing.T) {
	restTimes(t, time.Second, time.Minute, time.Minute)
	eachServer(t, func(t *testing.T, without crypto.Caps) {
		cli, tap, app := restPair(t, 10*time.Second, 5*time.Millisecond, without)
		echoed(t, app, "awake")
		cli.SetResting(true)
		time.Sleep(300 * time.Millisecond)
		l := cli.currentLink()
		tap.forget()
		time.Sleep(2500 * time.Millisecond)
		if d := echoed(t, app, "after"); d > 500*time.Millisecond {
			t.Errorf("%v for a packet after the mapping was forgotten", d)
		}
		if cli.currentLink() != l {
			t.Error("it took another session")
		}
	})
}

// longSleep is a client that has slept, no timer of it running, for longer than
// the server of before 313.05 waits, with a connection open. It returns when the
// screen comes on, and Check has been called.
func longSleep(t *testing.T, oneWay time.Duration, without crypto.Caps) (cli *Client, tap *restTap, was *link.Link, open net.Conn, began time.Time) {
	restTimes(t, time.Hour, time.Second, time.Second)
	cli, tap, _ = restPair(t, time.Second, oneWay, without)
	open, err := cli.OpenStream("192.0.2.1:443")
	if err != nil {
		t.Fatal(err)
	}
	if err := streamEcho(open, "one", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	cli.SetResting(true)
	tap.mute.Store(true) // whatever still goes on in this process does not in a phone that sleeps
	time.Sleep(3 * time.Second)
	tap.mute.Store(false)
	tap.forget()
	if without != 0 && tap.srv.forgetResting() != 1 { // this one waits for any client
		t.Fatal("the server had let the session go already")
	}
	was, began = cli.currentLink(), time.Now()
	cli.SetResting(false)
	cli.Check()
	return cli, tap, was, open, began
}

// Back at the screen after a long sleep, in which no timer of the client's
// ran: a server of before 313.05 has let the session go, and the first thing
// asked of the tunnel is answered two round trips later, not after the silence
// is found.
func TestCheckAfterALongSleep(t *testing.T) {
	const oneWay = 40 * time.Millisecond
	cli, _, l, old, began := longSleep(t, oneWay, before313)
	// What was open is told at once, and does not wait on what is gone.
	_ = old.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := old.Read(make([]byte, 1)); err == nil || time.Since(began) > 200*time.Millisecond {
		t.Errorf("the old connection: %v after %v", err, time.Since(began))
	}
	fresh, err := cli.OpenStream("192.0.2.1:443")
	if err != nil {
		t.Fatal(err)
	}
	if err := streamEcho(fresh, "two", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	took := time.Since(began)
	t.Logf("a connection opened with the screen carried after %v, at a round trip of %v", took, 2*oneWay)
	if took > time.Second {
		t.Errorf("it took %v", took)
	}
	if cli.currentLink() == l {
		t.Error("the session is still the one the server let go")
	}
}

// One of 313.05 or later has waited: what was open goes on.
func TestCheckAfterALongSleepWithAServerThatWaits(t *testing.T) {
	const oneWay = 40 * time.Millisecond
	cli, _, l, open, began := longSleep(t, oneWay, 0)
	if err := streamEcho(open, "two", 5*time.Second); err != nil {
		t.Fatalf("what was open before the sleep: %v", err)
	}
	took := time.Since(began)
	t.Logf("what was open carried after %v, at a round trip of %v", took, 2*oneWay)
	if took > 500*time.Millisecond {
		t.Errorf("it took %v", took)
	}
	time.Sleep(300 * time.Millisecond)
	if cli.currentLink() != l {
		t.Error("another session was made, though the server had kept this one")
	}
}

// A session that carries is kept, whatever the screen does.
func TestCheckKeepsWhatCarries(t *testing.T) {
	restTimes(t, time.Hour, time.Minute, time.Minute)
	eachServer(t, func(t *testing.T, without crypto.Caps) {
		cli, tap, app := restPair(t, time.Minute, 10*time.Millisecond, without)
		echoed(t, app, "awake")
		l, clients := cli.currentLink(), tap.clients.Load()
		for range 3 {
			cli.SetResting(true)
			time.Sleep(freshFor + 200*time.Millisecond)
			cli.SetResting(false)
			cli.Check()
			cli.Check()
			time.Sleep(300 * time.Millisecond)
		}
		if cli.currentLink() != l || tap.clients.Load() != clients {
			t.Error("another session was made")
		}
		echoed(t, app, "after")
	})
}

// The way to the server is gone for a moment as the screen comes on, as when
// the phone's Wi-Fi is still coming up: told that it is back (Check), the
// client carries at once.
func TestCheckWhenTheNetworkComesBack(t *testing.T) {
	restTimes(t, time.Hour, time.Second, time.Hour)
	eachServer(t, func(t *testing.T, without crypto.Caps) {
		cli, tap, app := restPair(t, time.Second, 20*time.Millisecond, without)
		cli.SetResting(true)
		time.Sleep(300 * time.Millisecond)
		tap.mute.Store(true)
		time.Sleep(2 * time.Second)
		cli.SetResting(false)
		cli.Check()
		time.Sleep(2200 * time.Millisecond)
		tap.mute.Store(false)
		cli.Check()
		if d := echoedAgain(t, app); d > 700*time.Millisecond {
			t.Errorf("%v after the network came back", d)
		} else {
			t.Logf("carried %v after the network came back", d)
		}
	})
}

// So it is where the first session is still being asked for.
func TestCheckBeforeTheFirstSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := Config{PSK: crypto.DerivePSK("a client at rest, test pre-shared key, long enough"), MaxWire: 1452, Policy: sizing.Auto, Obfs: true}
	conn := udpListen(t)
	defer conn.Close()
	go func() { _ = NewServer(conn, startEcho(ctx, t), cfg).Run(ctx) }()
	tap := newRestTap(ctx, t, conn.LocalAddr().(*net.UDPAddr), 5*time.Millisecond)
	tap.mute.Store(true)
	cli := NewPacketClient(&chanApp{in: make(chan []byte), out: make(chan []byte, 1)}, []*net.UDPAddr{tap.wire.LocalAddr().(*net.UDPAddr)}, cfg, time.Second)
	up := make(chan error, 1)
	go func() { up <- cli.Start(ctx) }()
	time.Sleep(2200 * time.Millisecond) // its next init would go at 3.75 s
	tap.mute.Store(false)
	began := time.Now()
	cli.Check()
	select {
	case err := <-up:
		if took := time.Since(began); err != nil || took > 700*time.Millisecond {
			t.Errorf("%v after %v", err, took)
		}
	case <-time.After(5 * time.Second):
		t.Error("no session")
	}
	cancel()
	cli.Wait()
}

// echoedAgain sends until something comes back, as an application would.
func echoedAgain(t *testing.T, app *chanApp) time.Duration {
	t.Helper()
	began := time.Now()
	for time.Since(began) < 10*time.Second {
		app.in <- []byte("again")
		select {
		case <-app.out:
			return time.Since(began)
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("nothing came back in 10 s")
	return 0
}

// A night without a network: the server is tried about once a beat, and not
// again and again.
func TestAtRestWithNoNetworkItIsPatient(t *testing.T) {
	timeout := handshakeTimeout
	handshakeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = timeout })
	restTimes(t, 2*time.Second, 3*time.Second, time.Hour)
	eachServer(t, func(t *testing.T, without crypto.Caps) {
		cli, tap, app := restPair(t, time.Minute, 5*time.Millisecond, without)
		echoed(t, app, "awake")
		cli.SetResting(true)
		time.Sleep(300 * time.Millisecond)
		tap.mute.Store(true)
		time.Sleep(4 * time.Second)
		turns, up := cli.phone.turns.Load(), tap.up.Load()
		time.Sleep(8 * time.Second)
		turns, up = cli.phone.turns.Load()-turns, tap.up.Load()-up
		t.Logf("8 s of no network at a beat of 1.6 to 2 s: %d turns, %d datagrams", turns, up)
		if up > 700 || turns > 20 { // a handshake is some 70 here; asked on and on it was 2000
			t.Errorf("%d datagrams and %d turns in 8 s without a network", up, turns)
		}
		tap.mute.Store(false)
		time.Sleep(2500 * time.Millisecond) // the next beat finds it, by itself
		if d := echoedAgain(t, app); d > 200*time.Millisecond {
			t.Errorf("%v for a packet once the network was back for a beat", d)
		}
	})
}

// The same under the QUIC look with something open, where each path would have its flow taken for cut
// and open others until one is answered.
func TestAtRestWithNoNetworkALookIsPatient(t *testing.T) {
	if underRace {
		t.Skip("a timer of a flow that nobody waits for reads handshakeTimeout after the test")
	}
	timeout := handshakeTimeout
	handshakeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = timeout })
	restTimes(t, 4*time.Second, 6*time.Second, time.Hour)
	cli, tap, _ := restPairBy(t, time.Minute, 5*time.Millisecond, 0, func(c *Config) {
		c.Obfs, c.Look, c.LookName, c.Rests = false, "quic", "example.com", true
	})
	str, err := cli.OpenStream("192.0.2.1:443")
	if err != nil {
		t.Fatal(err)
	}
	if err := streamEcho(str, "one", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	cli.SetResting(true)
	time.Sleep(300 * time.Millisecond)
	tap.mute.Store(true)
	time.Sleep(6 * time.Second)
	up, beats := tap.up.Load(), tap.beats.Load()
	time.Sleep(12 * time.Second)
	up, beats = tap.up.Load()-up, tap.beats.Load()-beats
	t.Logf("12 s of no network at a beat of 3.2 to 4 s: %d datagrams in %d bursts", up, beats)
	if up > 300 || beats > 24 { // asked on and on it was 37
		t.Errorf("%d datagrams in %d bursts in 12 s without a network", up, beats)
	}
	tap.mute.Store(false)
	cli.SetResting(false)
	cli.Check()
	if err := streamEcho(str, "two", 5*time.Second); err != nil {
		t.Errorf("the stream once the network was back: %v", err)
	}
}

// Whatever is called when, before Start and after the end.
func TestRestAndCheckAtAnyTime(t *testing.T) {
	cli := NewPacketClient(&chanApp{in: make(chan []byte), out: make(chan []byte)}, []*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: 1}}, Config{PSK: make([]byte, 32)}, time.Second)
	cli.SetResting(true)
	cli.Check()
	cli.SetResting(false)

	up, _, app := restPair(t, time.Minute, 0, 0)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					up.SetResting(i%2 == 0)
					up.Check()
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
	for range 50 {
		echoed(t, app, "busy")
	}
	close(stop)
	wg.Wait()
}

// A session whose paths go to one address (the QUIC look) is Silent once its path is dead, and
// stays so whatever else is asked on it. A question after a pause began its silence again: with
// the pauses growing, the look at it always came right behind a question, and a server that
// had begun anew was asked for no other session.
func TestADeadPathStaysSilentWhenAskedAgain(t *testing.T) {
	cli, tap, _ := restPair(t, time.Minute, 0, 0)
	l := cli.currentLink()
	l.AsOne()
	cli.SetResting(true)
	tap.mute.Store(true)
	for end := time.Now().Add(20 * time.Second); !l.Silent(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it is not found silent")
		}
		l.KeepaliveOn(0)
	}
	for range 2 {
		time.Sleep(2500 * time.Millisecond) // more than the link takes for a pause
		l.KeepaliveOn(0)
		if !l.Silent() {
			t.Fatal("one question more, and it is not silent any longer")
		}
	}
	// And who opens a page has another session asked for there and then.
	cli.phone.on.Store(false)
	for { // nobody else's
		select {
		case <-cli.silence:
			continue
		default:
		}
		break
	}
	gave := cli.phone.gaveUp.Load()
	tap.srv.closeAllSessions()
	tap.mute.Store(false)
	began := time.Now()
	c, err := cli.OpenStream("192.0.2.1:80")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for cli.currentLink() == l {
		if time.Since(began) > 7*time.Second { // one under way has its 5 s
			t.Fatalf("no other session (gave up: %v)", cli.phone.gaveUp.Load() != gave)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("another session after %v", time.Since(began))
}

// A stream connection that nobody has here is the server's word to nobody: one of 310, which
// says it again and again, is told so, and once for all that arrive together.
func TestAServersStrayStreamsAreEnded(t *testing.T) {
	eachServer(t, func(t *testing.T, without crypto.Caps) {
		cli, _, _ := restPair(t, time.Minute, 0, without)
		at := func() time.Time {
			cli.streamMu.Lock()
			defer cli.streamMu.Unlock()
			return cli.strayAt
		}
		ev := link.Event{Type: link.EventStream, Token: 0x80000001, Data: []byte{1, 1, 1}}
		cli.onStream(ev)
		first := at()
		if told := !first.IsZero(); told != (without != 0) {
			t.Fatalf("the server was told: %v", told)
		}
		cli.onStream(ev)
		if !at().Equal(first) {
			t.Fatal("it was told again at once")
		}
	})
}
