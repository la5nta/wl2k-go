package kiss

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"git.dl1thm.de/harenber/ax25engine/ax25"
)

// air joins two KISS-over-TCP clients by a byte relay, like two TNCs on a
// radio channel. It returns the address both TNCs dial, a function that
// silences the channel (the remote stops answering, the devices stay
// open) and a function that breaks it (the devices die).
func air(t *testing.T) (string, func(), func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	quiet := make(chan struct{})
	var quietOnce sync.Once
	silence := func() { quietOnce.Do(func() { close(quiet) }) }
	breakAir := func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	}
	t.Cleanup(breakAir)
	go func() {
		a, err := ln.Accept()
		if err != nil {
			return
		}
		b, err := ln.Accept()
		if err != nil {
			a.Close()
			return
		}
		mu.Lock()
		conns = append(conns, a, b)
		mu.Unlock()
		// relay copies src to dst; silenced bytes are dropped.
		relay := func(dst, src net.Conn) {
			buf := make([]byte, 4096)
			for {
				src.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
				n, err := src.Read(buf)
				if n > 0 {
					select {
					case <-quiet:
					default:
						dst.Write(buf[:n])
					}
				}
				if err != nil {
					if ne, ok := err.(net.Error); ok && ne.Timeout() {
						continue
					}
					return
				}
			}
		}
		go relay(a, b)
		go relay(b, a)
	}()
	return ln.Addr().String(), silence, breakAir
}

// testConfig is a Config with fast timers for the virtual channel.
func testConfig(device string) Config {
	return Config{
		Device:    device,
		RadioBaud: 38400,
		MaxFrame:  4,
		Params:    "F 20", // initial round trip time 200 ms
	}
}

func openPair(t *testing.T) (a, b *TNC) {
	t.Helper()
	addr, _, _ := air(t)
	a, err := Open(testConfig("tcp:"+addr), "DL0XR")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	b, err = Open(testConfig("tcp:"+addr), "DL1THM")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return a, b
}

func TestConnectExchange(t *testing.T) {
	a, b := openPair(t)

	ln, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := b.DialContext(ctx, "DL0XR")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	cb := conn.(*Conn)
	defer cb.Close()

	var ca *Conn
	select {
	case c := <-accepted:
		ca = c.(*Conn)
	case <-time.After(5 * time.Second):
		t.Fatal("accept timeout")
	}
	defer ca.Close()

	if got := cb.RemoteAddr().String(); got != "DL0XR" {
		t.Errorf("remote addr of caller: %q", got)
	}
	if got := ca.RemoteAddr().String(); got != "DL1THM" {
		t.Errorf("remote addr of listener: %q", got)
	}
	if got := cb.LocalAddr().Network(); got != "AX.25" {
		t.Errorf("network: %q", got)
	}

	// Caller to listener.
	msg := []byte("hello DL0XR")
	if _, err := cb.Write(msg); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 256)
	ca.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := ca.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf[:n], msg) {
		t.Fatalf("listener read %q, want %q", buf[:n], msg)
	}

	// Listener to caller.
	msg = []byte("hello DL1THM")
	if _, err := ca.Write(msg); err != nil {
		t.Fatal(err)
	}
	cb.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err = cb.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf[:n], msg) {
		t.Fatalf("caller read %q, want %q", buf[:n], msg)
	}

	// Flush blocks until the data is acknowledged.
	if err := cb.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	// A graceful close ends the link on both sides.
	if err := cb.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	ca.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := ca.Read(buf); err != io.EOF {
		t.Fatalf("read after close: want EOF, got %v", err)
	}
}

func TestTxBufferLen(t *testing.T) {
	addr, silence, _ := air(t)
	a, err := Open(testConfig("tcp:"+addr), "DL0XR")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	b, err := Open(testConfig("tcp:"+addr), "DL1THM")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })

	ln, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := b.DialContext(ctx, "DL0XR")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	cb := conn.(*Conn)

	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("accept timeout")
	}

	// Acknowledged data leaves nothing in the buffer.
	if _, err := cb.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := cb.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if got := cb.TxBufferLen(); got != 0 {
		t.Fatalf("after flush: %d bytes outstanding, want 0", got)
	}

	// Unacknowledged data is reported until the remote answers.
	silence()
	msg := make([]byte, 300)
	if _, err := cb.Write(msg); err != nil {
		t.Fatal(err)
	}
	if got := cb.TxBufferLen(); got != len(msg) {
		t.Fatalf("while unacknowledged: %d bytes outstanding, want %d", got, len(msg))
	}
}

func TestTransfer(t *testing.T) {
	a, b := openPair(t)

	ln, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := b.DialContext(ctx, "DL0XR")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	cb := conn.(*Conn)
	defer cb.Close()

	var ca *Conn
	select {
	case c := <-accepted:
		ca = c.(*Conn)
	case <-time.After(5 * time.Second):
		t.Fatal("accept timeout")
	}
	defer ca.Close()

	// 8 KB each way, written and read concurrently.
	const size = 8 * 1024
	toA := make([]byte, size)
	toB := make([]byte, size)
	for i := range toA {
		toA[i] = byte(i * 7)
		toB[i] = byte(i*13 + 5)
	}
	gotA := make([]byte, 0, size)
	gotB := make([]byte, 0, size)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		buf := make([]byte, 1024)
		for len(gotA) < size {
			ca.SetReadDeadline(time.Now().Add(20 * time.Second))
			n, err := ca.Read(buf)
			if err != nil {
				t.Errorf("listener read: %v", err)
				return
			}
			gotA = append(gotA, buf[:n]...)
		}
	}()
	go func() {
		defer wg.Done()
		buf := make([]byte, 1024)
		for len(gotB) < size {
			cb.SetReadDeadline(time.Now().Add(20 * time.Second))
			n, err := cb.Read(buf)
			if err != nil {
				t.Errorf("caller read: %v", err)
				return
			}
			gotB = append(gotB, buf[:n]...)
		}
	}()
	if _, err := cb.Write(toA); err != nil {
		t.Fatalf("caller write: %v", err)
	}
	if _, err := ca.Write(toB); err != nil {
		t.Fatalf("listener write: %v", err)
	}
	wg.Wait()
	if !bytes.Equal(gotA, toA) {
		t.Errorf("listener got %d bytes, content mismatch", len(gotA))
	}
	if !bytes.Equal(gotB, toB) {
		t.Errorf("caller got %d bytes, content mismatch", len(gotB))
	}
}

func TestDialRefused(t *testing.T) {
	_, b := openPair(t)
	// The other TNC has no listener: the connect is refused (busy).

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := b.DialContext(ctx, "DL0XR")
	if err == nil {
		t.Fatal("want error")
	}
	t.Logf("dial error: %v", err)
}

func TestDialFailure(t *testing.T) {
	_, b := openPair(t)
	// Nobody is registered as N0CALL: the connect times out (link failure).
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := b.DialContext(ctx, "N0CALL")
	if err == nil {
		t.Fatal("want error")
	}
	t.Logf("dial error: %v", err)
}

func TestCloseTimeoutKillsLink(t *testing.T) {
	addr, silence, _ := air(t)
	cfg := testConfig("tcp:" + addr)
	cfg.Params = "F 20;N 100" // slow engine timers: only the close timeout ends the link

	a, err := Open(cfg, "DL0XR")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(cfg, "DL1THM")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	ln, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := b.DialContext(ctx, "DL0XR")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	cb := conn.(*Conn)
	defer cb.Close()

	var ca net.Conn
	select {
	case ca = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("accept timeout")
	}

	// The remote stops answering (the channel is silenced, the devices
	// stay open). The engine's own timers are slow (N2 100), so only
	// the close timeout can end the link.
	silence()

	old := closeTimeout
	closeTimeout = time.Second
	defer func() { closeTimeout = old }()

	start := time.Now()
	err = cb.Close()
	if err == nil {
		t.Fatal("close: want a timeout error")
	}
	t.Logf("close returned after %v: %v", time.Since(start).Round(time.Millisecond), err)

	// The link must be gone from the engine: a redial to the same
	// station must not be refused with ErrExists.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	_, err = b.DialContext(ctx2, "DL0XR")
	if err == nil {
		t.Fatal("redial: want an error (nobody answers)")
	}
	if strings.Contains(err.Error(), "link exists") {
		t.Fatalf("redial refused by the lingering link: %v", err)
	}
	t.Logf("redial: %v", err)

	ca.Close()
}

// TestDoAfterTNCClosed checks that a request issued after Close fails
// instead of blocking forever; DialContext, Write and Flush rely on this.
func TestDoAfterTNCClosed(t *testing.T) {
	_, b := openPair(t)
	b.Close() // waits for the port goroutine to exit

	errc := make(chan error, 1)
	go func() {
		errc <- b.port.Do(context.Background(), func(e *ax25.Engine) {})
	}()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("want an error")
		}
		t.Logf("Do after Close: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Do blocked forever after TNC Close")
	}
}

// TestDialCloseRace dials with a context without deadline while the TNC
// is closed underneath the dial. The port goroutine is first blocked
// inside a request, so that the dial's request queues behind it; Close
// takes its snapshot while the port is blocked. When the port is unblocked
// it either runs the dial's request late (the conn lands in the map after
// Close's first snapshot) or exits with the request still queued. Over the
// iterations both happen; the dial must always return promptly.
func TestDialCloseRace(t *testing.T) {
	for i := 0; i < 20; i++ {
		func() {
			addr, _, _ := air(t)
			a, err := Open(testConfig("tcp:"+addr), "DL0XR")
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			b, err := Open(testConfig("tcp:"+addr), "DL1THM")
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()

			ln, err := a.Listen()
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()

			// Block the port goroutine inside a request.
			unblock := make(chan struct{})
			var unblockOnce sync.Once
			unblockFn := func() { unblockOnce.Do(func() { close(unblock) }) }
			defer unblockFn()
			started := make(chan struct{})
			go func() {
				_ = b.port.Do(context.Background(), func(e *ax25.Engine) {
					close(started)
					<-unblock
				})
			}()
			<-started

			// The dial's request queues behind the blocked one.
			errc := make(chan error, 1)
			go func() {
				_, err := b.DialContext(context.Background(), "DL0XR")
				errc <- err
			}()
			time.Sleep(10 * time.Millisecond)

			// Close takes its snapshot while the port is blocked and
			// waits for the port goroutine to exit.
			closec := make(chan struct{})
			go func() { b.Close(); close(closec) }()
			time.Sleep(10 * time.Millisecond)

			unblockFn()

			select {
			case <-errc:
				// Any result is fine, it must just return.
			case <-time.After(5 * time.Second):
				t.Fatalf("iteration %d: dial did not return after Close", i)
			}
			<-closec
		}()
	}
}

// TestOpenFailure checks that Open returns the real error of a device
// that does not exist, without waiting for a timeout.
func TestOpenFailure(t *testing.T) {
	start := time.Now()
	_, err := Open(testConfig("tcp:127.0.0.1:1"), "DL0XR")
	if err == nil {
		t.Fatal("want an error")
	}
	// The real dial error must be in the chain; its wording is
	// platform specific ("connection refused" on Linux, "actively
	// refused" on Windows, say), so check the type, not the text.
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("open error %v does not wrap the dial error", err)
	}
	if !strings.Contains(err.Error(), "tcp:127.0.0.1:1") {
		t.Fatalf("open error %v does not name the device", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("open took %v, want the immediate dial error", d)
	}
	t.Logf("open error after %v: %v", time.Since(start).Round(time.Millisecond), err)
}

// TestTNCLost checks that when the device dies, the connections and the
// listener fail and Ping reports the reason, so that the caller (Pat's
// ModemHub) can drop and reopen the modem.
func TestTNCLost(t *testing.T) {
	addr, _, breakAir := air(t)
	a, err := Open(testConfig("tcp:"+addr), "DL0XR")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(testConfig("tcp:"+addr), "DL1THM")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	ln, err := a.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// A link is up before the device dies.
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := b.DialContext(ctx, "DL0XR")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	var ca net.Conn
	select {
	case ca = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("accept timeout")
	}
	defer ca.Close()

	// The devices die.
	breakAir()

	// Ping reports the reason, on both TNCs.
	for name, tnc := range map[string]*TNC{"a": a, "b": b} {
		deadline := time.Now().Add(5 * time.Second)
		for {
			if err := tnc.Ping(); err != nil {
				t.Logf("%s ping: %v", name, err)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s ping still ok after the device died", name)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// The listener fails with the reason, not with ErrListenerClosed.
	if _, err := ln.Accept(); err == nil {
		t.Fatal("accept after device loss: want an error")
	} else if errors.Is(err, ErrListenerClosed) {
		t.Fatalf("accept after device loss: got ErrListenerClosed, want the TNC error")
	} else {
		t.Logf("accept after device loss: %v", err)
	}

	// The link ends: Read returns EOF.
	ca.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := ca.Read(make([]byte, 256)); err != io.EOF {
		t.Fatalf("read after device loss: want EOF, got %v", err)
	}

	// New dials and listens fail with the reason.
	if _, err := b.DialContext(context.Background(), "DL0XR"); err == nil {
		t.Fatal("dial after device loss: want an error")
	} else {
		t.Logf("dial after device loss: %v", err)
	}
	if _, err := a.Listen(); err == nil {
		t.Fatal("listen after device loss: want an error")
	} else {
		t.Logf("listen after device loss: %v", err)
	}
}
