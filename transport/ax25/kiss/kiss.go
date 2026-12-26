// Package kiss provides a net.Conn and net.Listener interface for AX.25
// on a KISS TNC.
//
// The AX.25 link layer is provided by the ax25engine module
// (git.dl1thm.de/harenber/ax25engine): this package runs its stack on the
// TNC and adapts the link API of the stack to the transport interfaces
// of wl2k-go, much like the agwpe package adapts an AGWPE TNC.
//
// # Architecture
//
// ax25engine contributes three packages: kiss (the KISS protocol codec
// and the serial/TCP device, including the SCS modem init), ax25 (the
// AX.25 link layer engine, a state machine without any I/O) and stack
// (a Port that runs one engine on one KISS device in a single
// goroutine). This package adds the host side that turns the link API
// of the stack into net.Conn and net.Listener:
//
//   - TNC owns one stack.Port and the device behind it. It implements
//     stack.Handler and receives the engine events (incoming and
//     established connects, data, disconnects) in the port's goroutine,
//     where they are distributed to the connections. Host requests
//     (dial, send, disconnect, polling of unacknowledged frames) run in
//     the same goroutine via Port.Do, so the engine stays
//     single-threaded.
//   - Conn is one AX.25 link. Write queues data with Engine.SendData
//     and blocks while more than MaxFrame frames are unacknowledged;
//     Flush waits until everything is acknowledged. Received data is
//     queued per connection and the room left is reported back to the
//     stack via Port.SetRoom, which makes the engine send RNR (own
//     busy) when the host does not read fast enough.
//   - Listener queues incoming connections. A connect is accepted when
//     a listener takes it and refused (DM) otherwise.
//
// All AX.25 timers and retries (T1, T2, T3, N2, DAMA) live in the
// ax25engine engine; this package only adapts its host API and does
// the flow control towards the net.Conn consumer.
package kiss

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.dl1thm.de/harenber/ax25engine/ax25"
	ax25kiss "git.dl1thm.de/harenber/ax25engine/kiss"
	"git.dl1thm.de/harenber/ax25engine/stack"

	"github.com/la5nta/wl2k-go/transport"
)

// Config describes how to reach a KISS TNC and how the AX.25 stack on it
// is parameterized.
type Config struct {
	// Name of the port, used in log lines. Empty defaults to the device.
	Name string

	// Device is a serial device ("/dev/ttyUSB0") or "tcp:host:port"
	// (Direwolf, soundmodem, a KISS-over-TCP bridge).
	Device string

	// Baud is the serial speed of the device; 0 defaults to 9600.
	Baud int

	// Init switches the TNC into KISS mode when the device is opened:
	// "" for a TNC that is in KISS mode already, "scs" for SCS PTC and
	// P4dragon modems (switched back to terminal mode on Close).
	Init string

	// SCSPacketBaud sets the packet radio speed of an SCS modem before KISS
	// mode starts (300, 1200, 9600, ...); 0 leaves it as it is.
	SCSPacketBaud int

	// Port is the KISS port of the TNC (0..15).
	Port uint8

	// RadioBaud is the speed on the air (1200, 9600, ...). The AX.25
	// timers follow the air time of the channel; 0 lets the stack learn it.
	RadioBaud int

	// Channel access parameters sent to the TNC: TXDelay, SlotTime and
	// TXTail in 10 ms units, Persistence 0..255. 0 keeps the default
	// (250 ms, 63, 100 ms, 30 ms).
	TXDelay     int
	Persistence int
	SlotTime    int
	TXTail      int
	FullDuplex  bool

	// MaxFrame is the number of I frames per burst (the AX.25 window);
	// 0 keeps the default.
	MaxFrame int

	// Params are additional AX.25 parameters in the notation of
	// TheFirmware ("N 10;@T2 10", lines separated by ';' or newline),
	// overriding the defaults.
	Params string

	// Monitor logs every frame sent and received.
	Monitor bool

	// Debug logs the SCS dialogue and the raw KISS bytes.
	Debug bool

	// Logger for the stack and the TNC; nil defaults to log.Default().
	Logger *log.Logger
}

// ErrTNCClosed is returned when the TNC is closed.
var ErrTNCClosed = errors.New("TNC closed")

// openTimeout is how long Open waits for the TNC to come up.
const openTimeout = 10 * time.Second

// TNC is a KISS TNC with the AX.25 stack running on it.
//
// It implements the modem interface of Pat: DialURLContext dials outgoing
// connections and Listen returns a listener for incoming ones.
type TNC struct {
	cfg    Config
	mycall string
	port   *stack.Port
	params ax25.Params

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	conns    map[uint32]*Conn
	listener *Listener
	closed   bool
}

// Open opens the KISS TNC of cfg, starts the AX.25 stack on it and registers
// mycall for incoming connections.
func Open(cfg Config, mycall string) (*TNC, error) {
	if cfg.Device == "" {
		return nil, errors.New("no device given")
	}
	if _, ok := ax25.ParseCallsign(mycall); !ok {
		return nil, fmt.Errorf("invalid callsign %q", mycall)
	}
	t := &TNC{cfg: cfg, mycall: mycall, conns: make(map[uint32]*Conn)}
	t.ctx, t.cancel = context.WithCancel(context.Background())

	// AX.25 parameters: the defaults of TheFirmware, plus the configured ones.
	text := ax25.DefaultParamsText
	if cfg.Params != "" {
		text += "\n" + strings.ReplaceAll(cfg.Params, ";", "\n")
	}
	t.params = ax25.ParseParams(text)
	if cfg.RadioBaud > 0 {
		t.params.Air = ax25.AirTime{Mode: ax25.AirRate, Rate: uint32(cfg.RadioBaud)}
	} else {
		t.params.Air = ax25.AirTime{Mode: ax25.AirLearn}
	}
	if cfg.MaxFrame > 0 {
		t.params.MaxFrame = uint32(cfg.MaxFrame)
	}

	kp := ax25kiss.DefaultParams()
	if cfg.TXDelay > 0 {
		kp.TXDelay = uint8(cfg.TXDelay)
	}
	if cfg.Persistence > 0 {
		kp.Persistence = uint8(cfg.Persistence)
	}
	if cfg.SlotTime > 0 {
		kp.SlotTime = uint8(cfg.SlotTime)
	}
	if cfg.TXTail > 0 {
		kp.TXTail = uint8(cfg.TXTail)
	}
	kp.FullDuplex = cfg.FullDuplex

	name := cfg.Name
	if name == "" {
		name = cfg.Device
	}
	t.port = stack.NewPort(0, stack.Config{
		Name: name,
		KISS: ax25kiss.Config{
			Device:        cfg.Device,
			Baud:          cfg.Baud,
			Port:          cfg.Port,
			Params:        kp,
			SendParams:    true,
			Init:          cfg.Init,
			SCSPacketBaud: cfg.SCSPacketBaud,
			Logger:        cfg.Logger,
			Debug:         cfg.Debug,
		},
		Params:  t.params,
		Monitor: cfg.Monitor,
		Logger:  cfg.Logger,
	}, t)
	t.port.SetRoom(t.room)

	t.wg.Add(1)
	go func() { defer t.wg.Done(); t.port.Run(t.ctx) }()

	// Wait for the TNC to open (and an SCS modem to enter KISS mode).
	deadline := time.Now().Add(openTimeout)
	for !t.port.Connected() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !t.port.Connected() {
		t.Close()
		return nil, fmt.Errorf("TNC %s did not come up (see log)", cfg.Device)
	}

	ctx, cancel := context.WithTimeout(t.ctx, 5*time.Second)
	defer cancel()
	t.port.AddCall(ctx, t.mycall)

	debugf("TNC %s open, %s registered", cfg.Device, t.mycall)
	return t, nil
}

// Close ends all connections and closes the TNC. An SCS modem is switched
// back to terminal mode.
func (t *TNC) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	ln := t.listener
	t.listener = nil
	conns := t.conns
	t.conns = make(map[uint32]*Conn)
	t.mu.Unlock()

	for _, c := range conns {
		c.setDead(ax25.ReasonNormal)
	}
	t.cancel()
	t.wg.Wait()

	// Requests that ran in the port goroutine after the snapshot above
	// (an in-flight dial, say) registered their conns in the new map.
	// Once Run has returned no more can register, so this catches them
	// all; without it such a conn would never be marked dead and its
	// dial would wait forever.
	t.mu.Lock()
	late := t.conns
	t.conns = make(map[uint32]*Conn)
	t.mu.Unlock()
	for _, c := range late {
		c.setDead(ax25.ReasonNormal)
	}
	if ln != nil {
		ln.Close()
	}
	return nil
}

// Ping reports whether the TNC is open.
func (t *TNC) Ping() error {
	if t.port.Connected() {
		return nil
	}
	return errors.New("TNC not connected")
}

// SendUI sends data as a UI frame from the own call to dst (used for beacons).
func (t *TNC) SendUI(data []byte, dst string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var ok bool
	if err := t.port.Do(ctx, func(e *ax25.Engine) { ok = e.SendUI(t.mycall, dst, ax25.PIDText, data) }); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("invalid callsign %q", dst)
	}
	return nil
}

// Listen returns a listener for incoming connections.
//
// Only one listener can be active at a time.
func (t *TNC) Listen() (net.Listener, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, ErrTNCClosed
	}
	if t.listener != nil {
		return nil, errors.New("listener already active")
	}
	ln := &Listener{tnc: t, conns: make(chan *Conn, 1), done: make(chan struct{})}
	t.listener = ln
	return ln, nil
}

// DialURLContext dials ax25:// and ax25+kiss:// URLs.
//
// See DialContext.
func (t *TNC) DialURLContext(ctx context.Context, url *transport.URL) (net.Conn, error) {
	switch url.Scheme {
	case "ax25", "ax25+kiss":
	default:
		return nil, fmt.Errorf("unsupported scheme '%s'", url.Scheme)
	}
	return t.DialContext(ctx, url.Target, url.Digis...)
}

// DialContext connects to target, optionally via the digipeaters via.
//
// If the context is cancelled while dialing, the link is ended before an
// error is returned.
func (t *TNC) DialContext(ctx context.Context, target string, via ...string) (net.Conn, error) {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return nil, ErrTNCClosed
	}
	path := target
	if len(via) > 0 {
		path += " " + strings.Join(via, " ")
	}
	c := newConn(t, 0, t.mycall, target, via)
	// In the port's goroutine: the link is known before the stack reports on it.
	err := t.port.Do(ctx, func(e *ax25.Engine) {
		h, err := e.Connect(t.mycall, path)
		if err != nil {
			c.connectErr = err
			return
		}
		c.handle = h
		t.mu.Lock()
		t.conns[h] = c
		t.mu.Unlock()
	})
	if err == nil {
		if c.connectErr != nil {
			err = c.connectErr
		} else {
			select {
			case <-c.connectedCh:
				return c, nil
			case <-c.deadCh:
				return nil, c.deadErr()
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
	}
	// No connection: end a link the callback may have created. The
	// callback runs in the port's goroutine; this runs after it.
	actx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	t.port.Do(actx, func(e *ax25.Engine) { e.Disconnect(c.handle, true) })
	return nil, err
}

// forget removes the connection of handle from the TNC.
func (t *TNC) forget(handle uint32) {
	t.mu.Lock()
	delete(t.conns, handle)
	t.mu.Unlock()
}

// conn returns the connection of handle, or nil.
func (t *TNC) conn(handle uint32) *Conn {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.conns[handle]
}

// maxQueue is the number of received data units queued per connection
// before the stack is asked to stop delivering (own busy).
const maxQueue = 32

// room reports how many more data units the connection of handle takes.
// It runs in the port's goroutine.
func (t *TNC) room(handle uint32) int64 {
	if c := t.conn(handle); c != nil {
		return c.room()
	}
	return 1 << 20
}

// PortEvent handles the events of the stack (stack.Handler). It runs in the
// port's goroutine and must not block.
func (t *TNC) PortEvent(p *stack.Port, e *ax25.Engine, ev ax25.Event) {
	switch ev.Kind {
	case ax25.EvIncoming:
		t.incoming(e, ev)
	case ax25.EvConnected:
		if c := t.conn(ev.Handle); c != nil {
			c.setConnected()
		} else {
			// A link we do not know: hang it up.
			e.Disconnect(ev.Handle, true)
		}
	case ax25.EvData:
		if c := t.conn(ev.Handle); c != nil {
			c.deliver(ev.Data)
		}
	case ax25.EvDisconnected:
		t.mu.Lock()
		c := t.conns[ev.Handle]
		delete(t.conns, ev.Handle)
		t.mu.Unlock()
		if c != nil {
			c.setDead(ev.Reason)
		}
	case ax25.EvConnectRequest:
		debugf("connect request from %s refused", ev.Path)
	case ax25.EvLinkReset:
		debugf("link reset %s - %s (remote %v)", ev.MyCall, ev.Path, ev.Remote)
	case ax25.EvFrameReject:
		debugf("frame reject %s - %s: %s (remote %v)", ev.MyCall, ev.Path, ax25.FormatFRMR(ev.FRMR), ev.Remote)
	}
}

// incoming answers an incoming connect: accepted when a listener takes the
// connection, refused (busy) otherwise.
func (t *TNC) incoming(e *ax25.Engine, ev ax25.Event) {
	peer := ev.Path
	if i := strings.IndexByte(peer, ' '); i >= 0 {
		peer = peer[:i]
	}
	t.mu.Lock()
	ln := t.listener
	t.mu.Unlock()
	if ln == nil {
		debugf("connect from %s refused: no listener", peer)
		e.Refuse(ev.Handle, true)
		return
	}
	c := newConn(t, ev.Handle, ev.MyCall, peer, nil)
	if !ln.enqueue(c) {
		debugf("connect from %s refused: listener busy", peer)
		e.Refuse(ev.Handle, true)
		return
	}
	t.mu.Lock()
	t.conns[ev.Handle] = c
	t.mu.Unlock()
	e.Accept(ev.Handle)
	debugf("connect from %s accepted", peer)
}

func debugf(format string, v ...interface{}) {
	if t, _ := strconv.ParseBool(os.Getenv("AX25KISS_DEBUG")); !t {
		return
	}
	log.Printf(format, v...)
}
