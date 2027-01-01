package kiss

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"git.dl1thm.de/harenber/ax25engine/ax25"
)

// pollInterval is how often the number of unacknowledged frames is polled.
const pollInterval = 20 * time.Millisecond

// closeTimeout bounds the graceful disconnect in Close. It is a variable
// so that tests can shorten it.
var closeTimeout = time.Minute

// Conn is an AX.25 connection on a KISS TNC.
type Conn struct {
	tnc    *TNC
	handle uint32
	src    string // own call
	dst    string // remote call
	via    []string

	// maxFrame is the number of unacknowledged frames the link takes
	// before Write blocks.
	maxFrame int

	connectErr error // of DialContext, set in the port's goroutine

	mu            sync.Mutex
	queue         [][]byte // received data waiting for Read
	readLeft      []byte   // partially read data unit
	dead          bool
	reason        ax25.Reason
	closing       bool // guard against Write calls once Close is called
	readDeadline  time.Time
	writeDeadline time.Time

	connectedCh chan struct{} // closed when an outgoing link is up
	deadCh      chan struct{} // closed when the link has ended
	dataNotify  chan struct{} // 1-buffered: data has arrived
	connOnce    sync.Once
	deadOnce    sync.Once
}

func newConn(t *TNC, handle uint32, src, dst string, via []string) *Conn {
	maxFrame := int(t.params.MaxFrame)
	if maxFrame < 1 {
		maxFrame = 1
	}
	return &Conn{
		tnc:         t,
		handle:      handle,
		src:         src,
		dst:         dst,
		via:         via,
		maxFrame:    maxFrame,
		connectedCh: make(chan struct{}),
		deadCh:      make(chan struct{}),
		dataNotify:  make(chan struct{}, 1),
	}
}

// room is the number of data units the connection still takes; it runs in
// the port's goroutine.
func (c *Conn) room() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := maxQueue - len(c.queue)
	if len(c.readLeft) > 0 {
		n--
	}
	if n < 0 {
		n = 0
	}
	return int64(n)
}

// deliver queues received data; it runs in the port's goroutine and must
// not block.
func (c *Conn) deliver(d []byte) {
	c.mu.Lock()
	c.queue = append(c.queue, d)
	c.mu.Unlock()
	select {
	case c.dataNotify <- struct{}{}:
	default:
	}
}

func (c *Conn) setConnected() {
	c.connOnce.Do(func() { close(c.connectedCh) })
}

func (c *Conn) setDead(r ax25.Reason) {
	c.deadOnce.Do(func() {
		c.mu.Lock()
		c.dead = true
		c.reason = r
		c.mu.Unlock()
		close(c.deadCh)
	})
}

func (c *Conn) isDead() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dead
}

// deadErr is the error of a dial that ended before the link was up.
func (c *Conn) deadErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.reason {
	case ax25.ReasonBusy:
		return errors.New("remote station busy")
	case ax25.ReasonLinkFailure:
		return errors.New("link failure")
	}
	return errors.New("disconnected")
}

func (c *Conn) Read(p []byte) (int, error) {
	ctx := context.Background()
	c.mu.Lock()
	d := c.readDeadline
	c.mu.Unlock()
	if !d.IsZero() {
		var cancel func()
		ctx, cancel = context.WithDeadline(ctx, d)
		defer cancel()
	}
	for {
		c.mu.Lock()
		if len(c.readLeft) > 0 {
			n := copy(p, c.readLeft)
			c.readLeft = c.readLeft[n:]
			c.mu.Unlock()
			return n, nil
		}
		if len(c.queue) > 0 {
			c.readLeft = c.queue[0]
			c.queue = c.queue[1:]
			c.mu.Unlock()
			continue
		}
		dead := c.dead
		c.mu.Unlock()
		if dead {
			return 0, io.EOF
		}
		select {
		case <-c.dataNotify:
		case <-c.deadCh:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

// Write sends p on the link, split into I frames of at most MaxInfo bytes.
//
// It blocks when more than MaxFrame frames are unacknowledged, so the send
// queue of the stack stays bounded.
func (c *Conn) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return 0, io.EOF
	}
	d := c.writeDeadline
	c.mu.Unlock()

	ctx := context.Background()
	if !d.IsZero() {
		var cancel func()
		ctx, cancel = context.WithDeadline(ctx, d)
		defer cancel()
	}
	written := 0
	for len(p) > 0 {
		n := min(len(p), ax25.MaxInfo)
		// Wait until the link has room for another frame.
		if err := c.waitOutstanding(ctx, func(n int) bool { return n <= c.maxFrame }); err != nil {
			return written, err
		}
		var ok bool
		chunk := p[:n]
		if err := c.tnc.port.Do(ctx, func(e *ax25.Engine) { ok = e.SendData(c.handle, chunk) }); err != nil {
			return written, err
		}
		if !ok {
			// The link is ending.
			return written, io.EOF
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// Flush implements the transport.Flusher interface: it blocks until all
// data of the link is acknowledged by the remote station.
func (c *Conn) Flush() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return c.waitOutstanding(ctx, func(n int) bool { return n == 0 })
}

// TxBufferLen implements the transport.TxBuffer interface: it returns the
// information bytes of the I frames queued or awaiting acknowledgement.
func (c *Conn) TxBufferLen() int {
	if c.isDead() {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var n int
	if err := c.tnc.port.Do(ctx, func(e *ax25.Engine) { n = e.OutstandingBytes(c.handle) }); err != nil {
		return 0
	}
	return n
}

// waitOutstanding blocks until stop reports true for the number of
// unacknowledged frames of the link, the link ends, or ctx expires.
func (c *Conn) waitOutstanding(ctx context.Context, stop func(int) bool) error {
	for {
		if c.isDead() {
			return io.EOF
		}
		var n int
		if err := c.tnc.port.Do(ctx, func(e *ax25.Engine) { n = e.Outstanding(c.handle) }); err != nil {
			return err
		}
		if stop(n) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.deadCh:
			return io.EOF
		case <-time.After(pollInterval):
		}
	}
}

// Close flushes the data of the link and disconnects gracefully. A link
// that has already ended is not an error. When the remote does not
// answer, Close gives up after closeTimeout and kills the link in the
// engine, so that a redial is not refused.
func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return nil
	}
	c.closing = true
	c.mu.Unlock()

	if err := c.Flush(); err == io.EOF {
		c.tnc.debugf("link closed while flushing")
		c.tnc.forget(c.handle)
		return nil
	}
	// Disconnect gracefully: the link ends when the data is through.
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	if err := c.tnc.port.Do(ctx, func(e *ax25.Engine) { e.Disconnect(c.handle, false) }); err != nil {
		return err
	}
	select {
	case <-c.deadCh:
		return nil
	case <-ctx.Done():
		// The remote does not answer. Forget the connection, but also end
		// the link in the engine: without this the link lingers until the
		// engine's own timers expire (N2 and @L — forever with N2 0), and
		// a redial to the same station would be refused with ErrExists.
		c.tnc.debugf("close timeout: killing the link")
		c.tnc.forget(c.handle)
		c.setDead(ax25.ReasonNormal)
		kctx, kcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer kcancel()
		_ = c.tnc.port.Do(kctx, func(e *ax25.Engine) { e.Kill(c.handle) })
		return ctx.Err()
	}
}

func (c *Conn) LocalAddr() net.Addr  { return addr{dest: c.src} }
func (c *Conn) RemoteAddr() net.Addr { return addr{dest: c.dst, digis: c.via} }

func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.mu.Unlock()
	return nil
}

func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.writeDeadline = t
	c.mu.Unlock()
	return nil
}

func (c *Conn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline, c.writeDeadline = t, t
	c.mu.Unlock()
	return nil
}
