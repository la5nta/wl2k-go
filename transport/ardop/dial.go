// Copyright 2015 Martin Hebnes Pedersen (LA5NTA). All rights reserved.
// Use of this source code is governed by the MIT-license that can be
// found in the LICENSE file.

package ardop

import (
	"context"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/la5nta/wl2k-go/transport"
)

// The default number of connect requests when dialing.
const DefaultConnectRequests = 10

// DialURL dials ardop:// URLs.
//
// The URL user, if present, temporarily overrides MYCALL. Restoration of the
// previous callsign is attempted on dial failure or connection close; errors
// are logged.
//
// Accepted query parameters:
//   - bw: The ARQ bandwidth for this connection.
//   - connect_requests: The number of connect frames to send before giving up (default: 10).
func (tnc *TNC) DialURL(url *transport.URL) (net.Conn, error) {
	return tnc.dialURL(context.Background(), url)
}

func (tnc *TNC) dialURL(ctx context.Context, url *transport.URL) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if url.Scheme != "ardop" {
		return nil, transport.ErrUnsupportedScheme
	}

	var bw Bandwidth
	if str := url.Params.Get("bw"); str != "" {
		var err error
		bw, err = BandwidthFromString(str)
		if err != nil {
			return nil, err
		}
	}

	var connectRequests int
	if str := url.Params.Get("connect_requests"); str != "" {
		var err error
		connectRequests, err = strconv.Atoi(url.Params.Get("connect_requests"))
		if err != nil {
			return nil, fmt.Errorf("invalid connect_requests value: %w", err)
		}
	}

	var mycall string
	if url.User != nil {
		mycall = url.User.Username()
	}
	if strings.IndexFunc(mycall, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return nil, fmt.Errorf("invalid source callsign")
	}
	return tnc.dialBandwidth(ctx, url.Target, bw, connectRequests, mycall)
}

// DialURLContext dials ardop:// URLs with cancellation support. See DialURL.
//
// After cancellation, the dial stops and attempts to disconnect and restore
// temporary settings. Each cleanup phase may wait up to five seconds.
// If the control writer stalls after accepting a command, cleanup may time
// out before that command is written; the modem state is then unconfirmed.
// A BusyFunc must return when its context is canceled.
func (tnc *TNC) DialURLContext(ctx context.Context, url *transport.URL) (net.Conn, error) {
	return tnc.dialURL(ctx, url)
}

// Dial dials a ARQ connection with default bandwidth and connect requests.
func (tnc *TNC) Dial(targetcall string) (net.Conn, error) {
	return tnc.DialBandwidth(targetcall, Bandwidth{}, DefaultConnectRequests)
}

// DialBandwidth dials a ARQ connection after setting the given ARQ bandwidth temporarily.
//
// The ARQ bandwidth setting is reverted on any Dial error and when calling conn.Close().
func (tnc *TNC) DialBandwidth(targetcall string, bw Bandwidth, connectRequests int) (net.Conn, error) {
	return tnc.dialBandwidth(context.Background(), targetcall, bw, connectRequests, "")
}

func (tnc *TNC) dialBandwidth(ctx context.Context, targetcall string, bw Bandwidth, connectRequests int, mycall string) (result net.Conn, retErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if tnc.closed {
		return nil, ErrTNCClosed
	}

	if connectRequests == 0 {
		connectRequests = DefaultConnectRequests
	}

	var defers []func(context.Context) error
	var disconnect bool
	defer func() {
		if retErr != nil {
			if ctx.Done() == nil {
				for _, fn := range defers {
					_ = fn(ctx)
				}
				return
			}
			if disconnect {
				cleanup, cancel := context.WithTimeout(context.Background(), dialCleanupTimeout)
				_, _, err := tnc.dialRequest(cleanup, cmdDisconnect, nil, cmdDisconnected, false)
				cancel()
				if err != nil {
					log.Printf("ardop: could not confirm canceled dial disconnect; modem may still connect or remain connected: %v", err)
				} else {
					tnc.connected = false
				}
			}
			for _, fn := range defers {
				if ctx.Err() == nil {
					err := fn(ctx)
					if err == nil {
						continue
					}
					if ctx.Err() == nil {
						log.Printf("ardop: failed to restore modem setting: %v", err)
						continue
					}
				}
				cleanup, cancel := context.WithTimeout(context.Background(), dialCleanupTimeout)
				err := fn(cleanup)
				cancel()
				if err != nil {
					log.Printf("ardop: failed to restore modem setting: %v", err)
				}
			}
			if err := ctx.Err(); err != nil {
				retErr = err
			}
		}
	}()

	if mycall != "" {
		if !tnc.Idle() {
			return nil, ErrConnectInProgress
		}
		current, _, err := tnc.dialRequest(ctx, cmdMyCall, nil, cmdMyCall, false)
		if err != nil {
			return nil, fmt.Errorf("get current callsign: %w", err)
		}
		original := current.(string)
		if !strings.EqualFold(original, mycall) {
			_, sent, err := tnc.dialRequest(ctx, cmdMyCall, mycall, cmdMyCall, false)
			if sent && (err == nil || ctx.Err() != nil) {
				defers = append(defers, func(ctx context.Context) error {
					_, _, err := tnc.dialRequest(ctx, cmdMyCall, original, cmdMyCall, true)
					if err != nil {
						if ctx.Done() == nil {
							log.Printf("ardop: failed to restore source callsign: %v", err)
						}
						return fmt.Errorf("restore source callsign: %w", err)
					}
					return nil
				})
			}
			if err != nil {
				return nil, fmt.Errorf("set source callsign: %w", err)
			}
		}
	}
	if !bw.IsZero() {
		current, _, err := tnc.dialRequest(ctx, cmdARQBW, nil, cmdARQBW, false)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Match the existing getString behavior; query errors are separate.
			current = ""
		}
		currentBw, err := BandwidthFromString(current.(string))
		if err != nil {
			return nil, fmt.Errorf("invalid ARQBW response: %w", err)
		}
		_, sent, err := tnc.dialRequest(ctx, cmdARQBW, bw, cmdARQBW, false)
		if sent && (err == nil || ctx.Err() != nil) {
			// Restore bandwidth before MYCALL, as with the existing close path.
			defers = append([]func(context.Context) error{func(ctx context.Context) error {
				_, _, err := tnc.dialRequest(ctx, cmdARQBW, currentBw, cmdARQBW, true)
				return err
			}}, defers...)
		}
		if err != nil {
			return nil, err
		}
	}

	// Handle busy channel with BusyFunc if provided.
	if tnc.busyFunc != nil {
		if abort := tnc.waitIfBusy(ctx, tnc.busyFunc); abort {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("aborted while waiting for clear channel")
		}
	}

	var err error
	disconnect, err = tnc.dialCall(ctx, targetcall, connectRequests)
	if err != nil {
		return nil, err
	}

	localCall, _, err := tnc.dialRequest(ctx, cmdMyCall, nil, cmdMyCall, false)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Match the existing MyCall behavior; query errors are separate.
		localCall = ""
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	onClose := make([]func() error, 0, len(defers))
	for _, fn := range defers {
		onClose = append(onClose, func() error {
			return fn(context.Background())
		})
	}

	tnc.data = &tncConn{
		remoteAddr: Addr{targetcall},
		localAddr:  Addr{localCall.(string)},
		ctrlOut:    tnc.out,
		dataOut:    tnc.dataOut,
		ctrlIn:     tnc.in,
		dataIn:     tnc.dataIn,
		eofChan:    make(chan struct{}),
		isTCP:      tnc.isTCP,
		onClose:    onClose,
	}

	return tnc.data, nil
}

// waitIfBusy waits for signal from the BusyFunc if the channel is busy.
func (tnc *TNC) waitIfBusy(parent context.Context, busyFunc BusyFunc) (abort bool) {
	if !tnc.Busy() {
		return false
	}

	// Start a goroutine to cancel the context if/when the channel clears
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	go func() {
		defer cancel()
		for tnc.Busy() && ctx.Err() == nil {
			time.Sleep(300 * time.Millisecond)
		}
	}()

	// Block until busyFunc returns
	return busyFunc(ctx)
}
