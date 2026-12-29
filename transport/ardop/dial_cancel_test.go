package ardop

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/la5nta/wl2k-go/transport"
)

func TestDialContextAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := (&TNC{}).DialURLContext(ctx, &transport.URL{Scheme: "ardop", Target: "N1TEST"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context cancellation", err)
	}
}

func TestDialCallResponse(t *testing.T) {
	for _, tc := range []struct {
		name       string
		message    ctrlMsg
		disconnect bool
		wantError  string
	}{
		{"connected", ctrlMsg{cmd: cmdConnected, value: []string{"N1TEST", "500"}}, true, ""},
		{"rejected", ctrlMsg{cmd: cmdFault, value: "rejected"}, false, "rejected"},
		{"timed out", ctrlMsg{cmd: cmdNewState, value: Disconnected}, false, ErrConnectTimeout.Error()},
	} {
		for _, cancellable := range []bool{false, true} {
			name := tc.name + "/legacy"
			if cancellable {
				name = tc.name + "/cancellable"
			}
			t.Run(name, func(t *testing.T) {
				in := newBroadcaster()
				out := make(chan string)
				tnc := &TNC{state: Disconnected, in: in, out: out}
				done := make(chan struct{})
				go func() {
					defer close(done)
					<-out
					in.Send(tc.message)
				}()
				ctx := context.Background()
				if cancellable {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					defer cancel()
				}
				disconnect, err := tnc.dialCall(ctx, "N1TEST", 10)
				if disconnect != tc.disconnect {
					t.Errorf("disconnect = %v, want %v", disconnect, tc.disconnect)
				}
				if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
					t.Errorf("error = %v, want %q", err, tc.wantError)
				}
				<-done
				in.Close()
			})
		}
	}
}

func TestDialKeepsExistingQueryFaultBehavior(t *testing.T) {
	for _, query := range []string{"ARQBW", "MYCALL"} {
		t.Run(query, func(t *testing.T) {
			in := newBroadcaster()
			out := make(chan string)
			tnc := &TNC{state: Disconnected, in: in, out: out, dataOut: make(chan []byte), dataIn: make(chan []byte)}
			done := make(chan struct{})
			go func() {
				defer close(done)
				for wire := range out {
					cmd, _, _ := strings.Cut(wire, " ")
					if cmd == query {
						in.Send(ctrlMsg{cmd: cmdFault, value: "query rejected"})
					} else if cmd == "ARQCALL" {
						in.Send(ctrlMsg{cmd: cmdConnected, value: []string{"N1TEST", "500"}})
					} else if cmd == "DISCONNECT" {
						in.Send(ctrlMsg{cmd: cmdDisconnected})
					}
				}
			}()
			u := &transport.URL{Scheme: "ardop", Target: "N1TEST"}
			if query == "ARQBW" {
				u.Params = url.Values{"bw": {"500MAX"}}
			}
			conn, err := tnc.DialURL(u)
			if query == "ARQBW" {
				if err == nil || !strings.Contains(err.Error(), "invalid ARQBW response") {
					t.Errorf("got %v, want existing bandwidth error", err)
				}
			} else {
				if err != nil {
					t.Fatalf("got %v, want existing successful dial", err)
				}
				if got := conn.LocalAddr().String(); got != "" {
					t.Errorf("got local address %q, want existing empty address", got)
				}
				if err := conn.Close(); err != nil {
					t.Errorf("close: %v", err)
				}
			}
			close(out)
			<-done
			in.Close()
		})
	}
}

func TestPlainDialKeepsWaitingForRestoration(t *testing.T) {
	testDialKeepsWaitingForRestoration(t, false)
}

func TestUncanceledContextDialKeepsWaitingForRestoration(t *testing.T) {
	testDialKeepsWaitingForRestoration(t, true)
}

func testDialKeepsWaitingForRestoration(t *testing.T, cancellable bool) {
	t.Helper()
	in := newBroadcaster()
	out := make(chan string)
	tnc := &TNC{state: Disconnected, in: in, out: out}
	restoring := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		call := "N0CALL"
		for wire := range out {
			cmd, value, _ := strings.Cut(wire, " ")
			switch cmd {
			case "MYCALL":
				if value == "N0CALL" {
					close(restoring)
					<-release
				}
				if value != "" {
					call = value
				}
				in.Send(ctrlMsg{cmd: cmdMyCall, value: call})
			case "ARQCALL":
				in.Send(ctrlMsg{cmd: cmdFault, value: "call rejected"})
			}
		}
	}()
	result := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		u := &transport.URL{Scheme: "ardop", Target: "N1TEST", User: url.User("N0CALL-T")}
		var err error
		if cancellable {
			_, err = tnc.DialURLContext(ctx, u)
		} else {
			_, err = tnc.DialURL(u)
		}
		result <- err
	}()
	select {
	case <-restoring:
	case <-time.After(time.Second):
		t.Fatal("dial did not start restoration")
	}
	select {
	case err := <-result:
		t.Fatalf("dial returned before restoration was acknowledged: %v", err)
	case <-time.After(dialCleanupTimeout + 150*time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "call rejected") {
			t.Errorf("got %v, want the dial error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("dial did not finish after restoration")
	}
	close(out)
	<-peerDone
	in.Close()
}

func TestCancellationDuringFailureCleanupRetriesRestoration(t *testing.T) {
	in := newBroadcaster()
	out := make(chan string)
	tnc := &TNC{state: Disconnected, in: in, out: out}
	firstRestore := make(chan struct{})
	secondRestore := make(chan struct{})
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		call, restores := "N0CALL", 0
		for wire := range out {
			cmd, value, _ := strings.Cut(wire, " ")
			switch cmd {
			case "MYCALL":
				if value == "N0CALL" {
					restores++
					if restores == 1 {
						close(firstRestore)
						continue
					}
					close(secondRestore)
				}
				if value != "" {
					call = value
				}
				in.Send(ctrlMsg{cmd: cmdMyCall, value: call})
			case "ARQCALL":
				in.Send(ctrlMsg{cmd: cmdFault, value: "call rejected"})
			}
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := tnc.DialURLContext(ctx, &transport.URL{Scheme: "ardop", Target: "N1TEST", User: url.User("N0CALL-T")})
		result <- err
	}()
	select {
	case <-firstRestore:
	case <-time.After(time.Second):
		t.Fatal("dial did not start restoration")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("got %v, want context cancellation", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled cleanup did not finish")
	}
	select {
	case <-secondRestore:
	default:
		t.Error("restoration was not retried")
	}
	close(out)
	<-peerDone
	in.Close()
}

func TestCanceledDialRestoresTemporarySettings(t *testing.T) {
	for _, stage := range []string{"callsign query", "callsign set", "bandwidth set", "connecting", "connected"} {
		t.Run(stage, func(t *testing.T) {
			in := newBroadcaster()
			out := make(chan string)
			tnc := &TNC{state: Disconnected, in: in, out: out, dataOut: make(chan []byte), dataIn: make(chan []byte)}
			reached := make(chan struct{})
			peerDone := make(chan struct{})
			commands := make(chan string, 20)
			go func() {
				defer close(peerDone)
				call, bandwidth := "N0CALL", "2000MAX"
				connected := false
				for wire := range out {
					commands <- wire
					cmd, value, _ := strings.Cut(wire, " ")
					switch cmd {
					case "MYCALL":
						if stage == "callsign set" && value == "N0CALL-T" {
							call = value // The modem applied the change without acknowledging it.
							close(reached)
							continue
						}
						if (stage == "callsign query" && value == "") || (stage == "connected" && connected && value == "") {
							close(reached)
							continue
						}
						if value != "" {
							call = value
						}
						in.Send(ctrlMsg{cmd: cmdMyCall, value: call})
					case "ARQBW":
						if stage == "bandwidth set" && value == "500MAX" {
							bandwidth = value
							close(reached)
							continue
						}
						if value != "" {
							bandwidth = value
						}
						in.Send(ctrlMsg{cmd: cmdARQBW, value: bandwidth})
					case "ARQCALL":
						if stage == "connecting" {
							close(reached)
							continue
						}
						connected = true
						in.Send(ctrlMsg{cmd: cmdConnected, value: []string{"N1TEST", "500"}})
					case "DISCONNECT":
						in.Send(ctrlMsg{cmd: cmdDisconnected})
					}
				}
			}()
			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)
			go func() {
				_, err := tnc.DialURLContext(ctx, &transport.URL{Scheme: "ardop", Target: "N1TEST", User: url.User("N0CALL-T"), Params: url.Values{"bw": {"500MAX"}}})
				result <- err
			}()
			select {
			case <-reached:
			case <-time.After(2 * time.Second):
				t.Fatal("dial did not reach the selected stage")
			}
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("got %v, want context cancellation", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("canceled dial did not complete cleanup")
			}
			if stage == "connected" && tnc.connected {
				t.Error("TNC remained marked connected after confirmed disconnect")
			}
			close(out)
			<-peerDone
			in.Close()
			close(commands)
			var got []string
			for wire := range commands {
				got = append(got, wire)
			}
			sequence := strings.Join(got, " | ")
			last := func(want string) int {
				for i := len(got) - 1; i >= 0; i-- {
					if got[i] == want {
						return i
					}
				}
				return -1
			}
			if stage != "callsign query" && last("MYCALL N0CALL") < 0 {
				t.Errorf("original callsign was not restored: %s", sequence)
			}
			if stage == "bandwidth set" || stage == "connecting" || stage == "connected" {
				bw, call := last("ARQBW 2000MAX"), last("MYCALL N0CALL")
				if bw < 0 || call <= bw {
					t.Errorf("settings were not restored in order: %s", sequence)
				}
			}
			if (stage == "connecting" || stage == "connected") && !strings.Contains(sequence, "DISCONNECT") {
				t.Errorf("active call was not disconnected: %s", sequence)
			}
			if stage != "connecting" && stage != "connected" && strings.Contains(sequence, "ARQCALL") {
				t.Errorf("call was started after cancellation: %s", sequence)
			}
		})
	}
}

func TestDialRestorationWaitsForCorrectAcknowledgment(t *testing.T) {
	in := newBroadcaster()
	out := make(chan string)
	tnc := &TNC{in: in, out: out}
	seen := make(chan struct{})
	ack := make(chan struct{})
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		<-out
		in.Send(ctrlMsg{cmd: cmdMyCall, value: "N0CALL-T"}) // Late override acknowledgment.
		close(seen)
		<-ack
		in.Send(ctrlMsg{cmd: cmdMyCall, value: "N0CALL"})
	}()
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, _, err := tnc.dialRequest(ctx, cmdMyCall, "N0CALL", cmdMyCall, true)
		done <- err
	}()
	<-seen
	select {
	case err := <-done:
		t.Fatalf("restoration accepted the stale acknowledgment: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(ack)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	<-peerDone
	in.Close()
}

func TestCanceledDialListenerIsReleasedWithoutMoreEvents(t *testing.T) {
	in := newBroadcaster()
	listener, err := in.listenDial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()
	select {
	case _, ok := <-listener.Msgs():
		if ok {
			t.Error("listener received an unexpected message")
		}
	case <-time.After(time.Second):
		t.Error("closed listener was not released")
	}
	in.Close()
}

func TestCanceledDialStopsBusyWait(t *testing.T) {
	in := newBroadcaster()
	tnc := &TNC{state: Disconnected, in: in, busy: true}
	started := make(chan struct{})
	tnc.busyFunc = func(ctx context.Context) bool {
		close(started)
		<-ctx.Done()
		return true
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := tnc.DialURLContext(ctx, &transport.URL{Scheme: "ardop", Target: "N1TEST"})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("busy callback did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("got %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Error("busy callback did not stop")
	}
	in.Close()
}

func TestDialSendDuringTNCShutdown(t *testing.T) {
	for i := 0; i < 10; i++ {
		tnc := &TNC{in: newBroadcaster(), out: make(chan string), dataOut: make(chan []byte), ctrl: nopReadWriteCloser{}}
		started := make(chan struct{})
		result := make(chan error, 1)
		go func() {
			close(started)
			_, err := tnc.dialSend(context.Background(), "MYCALL")
			result <- err
		}()
		<-started
		time.Sleep(time.Millisecond) // Give the sender an opportunity to block.
		shutdown := make(chan struct{})
		go func() { tnc.close(); close(shutdown) }()
		select {
		case err := <-result:
			if !errors.Is(err, ErrTNCClosed) {
				t.Errorf("got %v, want ErrTNCClosed", err)
			}
		case <-time.After(time.Second):
			t.Fatal("dial sender did not stop")
		}
		select {
		case <-shutdown:
		case <-time.After(time.Second):
			t.Fatal("TNC shutdown did not finish")
		}
		if _, err := tnc.dialSend(context.Background(), "MYCALL"); !errors.Is(err, ErrTNCClosed) {
			t.Errorf("send after shutdown: got %v, want ErrTNCClosed", err)
		}
	}
}

func TestCanceledDialBoundsUnresponsiveCleanup(t *testing.T) {
	for _, withheld := range []string{"disconnect", "restore"} {
		t.Run(withheld, func(t *testing.T) {
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(previous) })
			in := newBroadcaster()
			out := make(chan string)
			tnc := &TNC{state: Disconnected, in: in, out: out}
			reached := make(chan struct{})
			peerDone := make(chan struct{})
			go func() {
				defer close(peerDone)
				call := "N0CALL"
				for wire := range out {
					cmd, value, _ := strings.Cut(wire, " ")
					switch cmd {
					case "MYCALL":
						if withheld == "restore" && value == "N0CALL" {
							continue
						}
						if value != "" {
							call = value
						}
						in.Send(ctrlMsg{cmd: cmdMyCall, value: call})
					case "ARQCALL":
						close(reached)
					case "DISCONNECT":
						if withheld != "disconnect" {
							in.Send(ctrlMsg{cmd: cmdDisconnected})
						}
					}
				}
			}()
			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)
			go func() {
				_, err := tnc.DialURLContext(ctx, &transport.URL{Scheme: "ardop", Target: "N1TEST", User: url.User("N0CALL-T")})
				result <- err
			}()
			select {
			case <-reached:
			case <-time.After(time.Second):
				t.Fatal("dial did not start")
			}
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("got %v, want context cancellation", err)
				}
			case <-time.After(dialCleanupTimeout + 3*time.Second):
				t.Fatal("unresponsive cleanup exceeded its timeout")
			}
			if withheld == "disconnect" && !strings.Contains(logs.String(), "modem may still connect or remain connected") {
				t.Errorf("missing warning about unconfirmed disconnect: %s", logs.String())
			}
			close(out)
			<-peerDone
			in.Close()
		})
	}
}

func TestCanceledDialRestoresCallAfterBandwidthTimeout(t *testing.T) {
	in := newBroadcaster()
	out := make(chan string)
	tnc := &TNC{state: Disconnected, in: in, out: out}
	reached := make(chan struct{})
	restored := make(chan struct{})
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		call := "N0CALL"
		for wire := range out {
			cmd, value, _ := strings.Cut(wire, " ")
			switch cmd {
			case "MYCALL":
				if value != "" {
					call = value
					if value == "N0CALL" {
						close(restored)
					}
				}
				in.Send(ctrlMsg{cmd: cmdMyCall, value: call})
			case "ARQBW":
				if value == "2000MAX" { // The bandwidth restoration is not acknowledged.
					continue
				}
				if value == "" {
					value = "2000MAX"
				}
				in.Send(ctrlMsg{cmd: cmdARQBW, value: value})
			case "ARQCALL":
				close(reached)
			case "DISCONNECT":
				in.Send(ctrlMsg{cmd: cmdDisconnected})
			}
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := tnc.DialURLContext(ctx, &transport.URL{Scheme: "ardop", Target: "N1TEST", User: url.User("N0CALL-T"), Params: url.Values{"bw": {"500MAX"}}})
		result <- err
	}()
	select {
	case <-reached:
	case <-time.After(time.Second):
		t.Fatal("dial did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("got %v, want context cancellation", err)
		}
	case <-time.After(dialCleanupTimeout + 3*time.Second):
		t.Fatal("cleanup did not finish")
	}
	select {
	case <-restored:
	default:
		t.Error("callsign restoration was skipped after bandwidth timed out")
	}
	close(out)
	<-peerDone
	in.Close()
}
