package kiss

import (
	"errors"
	"net"
	"sync"
)

// ErrListenerClosed is returned by Accept after the listener is closed.
var ErrListenerClosed = errors.New("listener closed")

// Listener accepts incoming AX.25 connections of a TNC.
type Listener struct {
	tnc   *TNC
	conns chan *Conn
	done  chan struct{}
	once  sync.Once
	err   error // the Accept error, set before done is closed
}

// enqueue offers an incoming connection to the listener. It reports false
// when the listener is closed or busy; it runs in the port's goroutine and
// must not block.
func (ln *Listener) enqueue(c *Conn) bool {
	select {
	case <-ln.done:
		return false
	case ln.conns <- c:
		return true
	default:
		return false
	}
}

func (ln *Listener) Accept() (net.Conn, error) {
	for {
		select {
		case c := <-ln.conns:
			if c.isDead() {
				// The remote gave up before we accepted.
				continue
			}
			return c, nil
		case <-ln.done:
			return nil, ln.err
		}
	}
}

func (ln *Listener) Addr() net.Addr { return addr{dest: ln.tnc.mycall} }

// closeWith ends the listener; Accept returns err.
func (ln *Listener) closeWith(err error) {
	ln.once.Do(func() {
		ln.err = err
		close(ln.done)
		ln.tnc.mu.Lock()
		if ln.tnc.listener == ln {
			ln.tnc.listener = nil
		}
		ln.tnc.mu.Unlock()
		// Hang up the connections still waiting in the queue.
		for {
			select {
			case c := <-ln.conns:
				go c.Close()
			default:
				return
			}
		}
	})
}

func (ln *Listener) Close() error {
	ln.closeWith(ErrListenerClosed)
	return nil
}

// fail ends the listener because the TNC was lost; Accept returns err.
func (ln *Listener) fail(err error) {
	ln.closeWith(err)
}
