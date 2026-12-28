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
	"github.com/AFK-in-RL/tsubasa/sizing"
)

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
func restPair(t *testing.T, idle time.Duration, delay time.Duration) (*Client, *restTap, *chanApp) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cfg := Config{
		PSK: crypto.DerivePSK("a client at rest, test pre-shared key, long enough"), MaxWire: 1452, Policy: sizing.Auto,
		Idle: idle, FEC: FECConfig{Enabled: true, HARQ: true}, Reorder: true, Obfs: true, Calibrate: true,
	}
	conn := udpListen(t)
	scfg := cfg
	scfg.Calibrate, scfg.Streams = false, true
	srv := NewServer(conn, startEcho(ctx, t), scfg)
	srv.streamDial = func(context.Context, string) (net.Conn, error) {
		near, far := net.Pipe()
		go func() { _, _ = io.Copy(far, far); far.Close() }()
		return near, nil
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = srv.Run(ctx) }()
	tap := newRestTap(ctx, t, conn.LocalAddr().(*net.UDPAddr), delay)
	app := &chanApp{in: make(chan []byte, 64), out: make(chan []byte, 64)}
	cli := NewPacketClient(app, []*net.UDPAddr{tap.wire.LocalAddr().(*net.UDPAddr)}, cfg, 300*time.Millisecond)
	t.Cleanup(func() { cancel(); cli.Wait(); conn.Close(); <-served })
	if err := cli.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); !keepaliveAnswered(cli) || !cli.StreamsAvailable(); time.Sleep(10 * time.Millisecond) {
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

func wantParked(t *testing.T, cli *Client) {
	t.Helper()
	// explore, failover, way out, FEC; and ackLoop, once it has begun.
	for end := time.Now().Add(restSettle + 6*time.Second); cli.rest.parked.Load() < 5; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d loops at rest", cli.rest.parked.Load())
		}
	}
}

// At rest nothing runs by a clock and nothing goes on the wire but the beat;
// the session outlasts the server's patience; and what is sent, or comes, goes
// as fast as awake.
func TestAtRestOnlyTheBeat(t *testing.T) {
	restTimes(t, 700*time.Millisecond, time.Minute, time.Minute)
	cli, tap, app := restPair(t, 3*time.Second, 10*time.Millisecond)
	str, err := cli.OpenStream("192.0.2.1:443")
	if err != nil {
		t.Fatal(err)
	}
	if err := streamEcho(str, "one", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	echoed(t, app, "awake")

	turns, up := cli.rest.turns.Load(), tap.up.Load()
	time.Sleep(time.Second)
	awakeTurns, awakeUp := cli.rest.turns.Load()-turns, tap.up.Load()-up

	cli.SetResting(true)
	wantParked(t, cli)
	_, l := cli.currentWire()
	turns, up, beats, clients := cli.rest.turns.Load(), tap.up.Load(), tap.beats.Load(), tap.clients.Load()
	const watched = 7 * time.Second // more than twice what the server waits
	time.Sleep(watched)
	turns, up, beats = cli.rest.turns.Load()-turns, tap.up.Load()-up, tap.beats.Load()-beats
	t.Logf("awake: %d turns and %d datagrams a second; at rest, with a beat every 0.6 s: %.1f and %.1f, in %d bursts of %v",
		awakeTurns, awakeUp, float64(turns)/watched.Seconds(), float64(up)/watched.Seconds(), beats, watched)
	if beats < 8 || beats > 16 { // a slow machine splits one now and then
		t.Errorf("%d bursts of datagrams in %v at a beat of 560 to 700 ms", beats, watched)
	}
	if perBeat := float64(turns) / float64(beats); perBeat > 16 {
		t.Errorf("%.1f turns of the loops for each beat", perBeat)
	}
	if perBeat := float64(up) / float64(beats); perBeat > 5 {
		t.Errorf("%.1f datagrams for each beat", perBeat)
	}
	if _, cur := cli.currentWire(); cur != l || tap.clients.Load() != clients {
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
	if n := cli.rest.parked.Load(); n > 0 {
		time.Sleep(50 * time.Millisecond)
	}
	if n := cli.rest.parked.Load(); n != 0 {
		t.Errorf("%d loops go on resting", n)
	}
	turns = cli.rest.turns.Load()
	time.Sleep(time.Second)
	if got := cli.rest.turns.Load() - turns; got < awakeTurns/2 {
		t.Errorf("%d turns a second awake again, %d before", got, awakeTurns)
	}
}

// A translator that has forgotten the mapping keeps what the server sends from
// the client until the client sends: the beat does.
func TestAtRestTheBeatOpensTheWayBack(t *testing.T) {
	restTimes(t, time.Second, time.Minute, time.Minute)
	cli, tap, app := restPair(t, 10*time.Second, 5*time.Millisecond)
	echoed(t, app, "awake")
	cli.SetResting(true)
	wantParked(t, cli)
	_, l := cli.currentWire()
	tap.forget()
	time.Sleep(2500 * time.Millisecond)
	if d := echoed(t, app, "after"); d > 500*time.Millisecond {
		t.Errorf("%v for a packet after the mapping was forgotten", d)
	}
	if _, cur := cli.currentWire(); cur != l {
		t.Error("it took another session")
	}
}

// Back at the screen after a long sleep, in which no timer of the client's
// ran: the server has let the session go, and the first thing asked of the
// tunnel is answered two round trips later, not after the silence is found.
func TestCheckAfterALongSleep(t *testing.T) {
	restTimes(t, time.Hour, time.Second, time.Second)
	const oneWay = 40 * time.Millisecond
	cli, tap, _ := restPair(t, time.Second, oneWay)
	old, err := cli.OpenStream("192.0.2.1:443")
	if err != nil {
		t.Fatal(err)
	}
	if err := streamEcho(old, "one", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	cli.SetResting(true)
	wantParked(t, cli)
	time.Sleep(3 * time.Second) // no beat: the server's patience ends
	_, l := cli.currentWire()

	began := time.Now()
	cli.SetResting(false)
	cli.Check()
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
	if _, cur := cli.currentWire(); cur == l {
		t.Error("the session is still the one the server let go")
	}
	_ = tap
}

// A session that carries is kept, whatever the screen does.
func TestCheckKeepsWhatCarries(t *testing.T) {
	restTimes(t, time.Hour, time.Minute, time.Minute)
	cli, tap, app := restPair(t, time.Minute, 10*time.Millisecond)
	echoed(t, app, "awake")
	_, l := cli.currentWire()
	clients := tap.clients.Load()
	for range 3 {
		cli.SetResting(true)
		time.Sleep(freshFor + 200*time.Millisecond)
		cli.SetResting(false)
		cli.Check()
		cli.Check()
		time.Sleep(300 * time.Millisecond)
	}
	if _, cur := cli.currentWire(); cur != l || tap.clients.Load() != clients {
		t.Error("another session was made")
	}
	echoed(t, app, "after")
}

// The way to the server is gone for a moment as the screen comes on, as when
// the phone's Wi-Fi is still coming up: told that it is back (Check), the
// client carries at once.
func TestCheckWhenTheNetworkComesBack(t *testing.T) {
	restTimes(t, time.Hour, time.Second, time.Hour)
	cli, tap, app := restPair(t, time.Second, 20*time.Millisecond)
	cli.SetResting(true)
	wantParked(t, cli)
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
	cli, tap, app := restPair(t, time.Minute, 5*time.Millisecond)
	echoed(t, app, "awake")
	cli.SetResting(true)
	wantParked(t, cli)
	tap.mute.Store(true)
	time.Sleep(4 * time.Second)
	turns, up := cli.rest.turns.Load(), tap.up.Load()
	time.Sleep(8 * time.Second)
	turns, up = cli.rest.turns.Load()-turns, tap.up.Load()-up
	t.Logf("8 s of no network at a beat of 1.6 to 2 s: %d turns, %d datagrams", turns, up)
	if up > 60 || turns > 300 {
		t.Errorf("%d datagrams and %d turns in 8 s without a network", up, turns)
	}
	tap.mute.Store(false)
	time.Sleep(2500 * time.Millisecond) // the next beat finds it, by itself
	if d := echoedAgain(t, app); d > 200*time.Millisecond {
		t.Errorf("%v for a packet once the network was back for a beat", d)
	}
}

// Whatever is called when, before Start and after the end.
func TestRestAndCheckAtAnyTime(t *testing.T) {
	cli := NewPacketClient(&chanApp{in: make(chan []byte), out: make(chan []byte)}, []*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: 1}}, Config{PSK: make([]byte, 32)}, time.Second)
	cli.SetResting(true)
	cli.Check()
	cli.SetResting(false)

	up, _, app := restPair(t, time.Minute, 0)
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
