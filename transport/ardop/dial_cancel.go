package ardop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const dialCleanupTimeout = 5 * time.Second

// dialSend reports whether the command was handed to the control writer.
func (tnc *TNC) dialSend(ctx context.Context, line string) (bool, error) {
	tnc.dialSendMu.RLock()
	defer tnc.dialSendMu.RUnlock()
	if tnc.dialOutClosed {
		return false, ErrTNCClosed
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-tnc.in.done:
		return false, ErrTNCClosed
	case tnc.out <- line:
		return true, nil
	}
}

// dialRequest handles only the commands issued during a dial. A restoration
// waits for the requested value, not a delayed acknowledgement of the override.
func (tnc *TNC) dialRequest(ctx context.Context, cmd command, param interface{}, response command, restoring bool) (interface{}, bool, error) {
	// Non-cancelable dials keep the existing query and setting behavior.
	if ctx.Done() == nil && response == cmd && (cmd == cmdMyCall || cmd == cmdARQBW) {
		if param == nil {
			value, err := tnc.get(cmd)
			return value, false, err
		}
		err := tnc.set(cmd, param)
		return nil, err == nil, err
	}
	r, err := tnc.in.listenDial(ctx)
	if err != nil {
		return nil, false, err
	}
	defer r.Close()
	line := string(cmd)
	if param != nil {
		line = fmt.Sprintf("%s %v", cmd, param)
	}
	sent, err := tnc.dialSend(ctx, line)
	if err != nil {
		return nil, sent, err
	}
	for {
		select {
		case <-ctx.Done():
			return nil, sent, ctx.Err()
		case msg, ok := <-r.Msgs():
			if !ok {
				return nil, sent, ErrTNCClosed
			}
			if msg.cmd == cmdFault {
				return nil, sent, errors.New(msg.String())
			}
			if response == cmdDisconnected && msg.cmd == cmdNewState && msg.State() == Disconnected {
				return msg.value, sent, nil
			}
			if response == cmdConnected && msg.cmd == cmdNewState && msg.State() == Disconnected {
				return nil, sent, ErrConnectTimeout
			}
			if msg.cmd == response && (!restoring || restoredValue(cmd, param, msg.value)) {
				return msg.value, sent, nil
			}
		}
	}
}

func restoredValue(cmd command, wanted, got interface{}) bool {
	switch cmd {
	case cmdMyCall:
		want, ok := wanted.(string)
		actual, actualOK := got.(string)
		if !ok || !actualOK {
			return false
		}
		normalize := func(s string) string { return strings.TrimSuffix(strings.ToUpper(s), "-0") }
		return normalize(want) == normalize(actual)
	case cmdARQBW:
		want, ok := wanted.(Bandwidth)
		actual, actualOK := got.(string)
		if !ok || !actualOK {
			return false
		}
		bw, err := BandwidthFromString(strings.ToUpper(actual))
		return err == nil && bw == want
	}
	return true
}

// dialCall reports whether a sent call might still need to be disconnected.
func (tnc *TNC) dialCall(ctx context.Context, target string, repeat int) (bool, error) {
	if ctx.Done() == nil {
		err := tnc.arqCall(target, repeat)
		return err == nil, err
	}
	if !tnc.Idle() {
		return false, ErrConnectInProgress
	}
	_, sent, err := tnc.dialRequest(ctx, cmdARQCall, fmt.Sprintf("%s %d", target, repeat), cmdConnected, false)
	if err != nil {
		return sent && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)), err
	}
	tnc.connected = true
	return true, ctx.Err()
}
