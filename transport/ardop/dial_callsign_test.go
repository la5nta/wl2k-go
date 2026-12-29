package ardop

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/url"
	"strings"
	"testing"

	"github.com/la5nta/wl2k-go/transport"
)

func TestDialURLSourceCall(t *testing.T) {
	for _, tc := range []struct {
		name, user, want                                                         string
		failDial, rejectOverride, failGet, failRestore, abortBusy, withBandwidth bool
		failBWGet, failBWSet                                                     bool
	}{
		{name: "default", want: "N0CALL"},
		{name: "same callsign", user: "N0CALL", want: "N0CALL"},
		{name: "radio only", user: "N0CALL-T", want: "N0CALL-T"},
		{name: "override", user: "N2TEST", want: "N2TEST"},
		{name: "failed dial restores", user: "N0CALL-T", want: "N0CALL-T", failDial: true},
		{name: "rejected override", user: "N0CALL-T", rejectOverride: true},
		{name: "get callsign failure", user: "N0CALL-T", failGet: true},
		{name: "dial restore failure is logged", user: "N0CALL-T", failDial: true, failRestore: true},
		{name: "close restore failure is logged", user: "N0CALL-T", want: "N0CALL-T", failRestore: true},
		{name: "busy abort restores callsign", user: "N0CALL-T", abortBusy: true},
		{name: "busy abort restores bandwidth", abortBusy: true, withBandwidth: true},
		{name: "busy abort restores bandwidth and callsign", user: "N0CALL-T", abortBusy: true, withBandwidth: true},
		{name: "failed dial restores bandwidth and callsign", user: "N0CALL-T", failDial: true, withBandwidth: true},
		{name: "close restores bandwidth and callsign", user: "N0CALL-T", want: "N0CALL-T", withBandwidth: true},
		{name: "failed bandwidth query restores callsign", user: "N0CALL-T", withBandwidth: true, failBWGet: true},
		{name: "rejected bandwidth change restores callsign", user: "N0CALL-T", withBandwidth: true, failBWSet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			if tc.failRestore {
				oldOutput := log.Writer()
				log.SetOutput(&logged)
				t.Cleanup(func() { log.SetOutput(oldOutput) })
			}
			out := make(chan string)
			tnc := &TNC{state: Disconnected, in: newBroadcaster(), out: out,
				dataOut: make(chan []byte), dataIn: make(chan []byte)}
			if tc.abortBusy {
				tnc.busy = true
				tnc.busyFunc = func(context.Context) bool { return true }
			}
			commands := make(chan string, 20)
			done := make(chan struct{})
			go func() {
				defer close(done)
				call := "N0CALL"
				bandwidth := "2000MAX"
				for cmd := range out {
					commands <- cmd
					key, value, _ := strings.Cut(cmd, " ")
					switch key {
					case "MYCALL":
						if (tc.failGet && value == "") || (tc.failRestore && value == "N0CALL") {
							tnc.in.Send(ctrlMsg{cmd: cmdFault, value: "callsign operation failed"})
							continue
						}
						if tc.rejectOverride && value == tc.user {
							tnc.in.Send(ctrlMsg{cmd: cmdFault, value: "rejected"})
							continue
						}
						if value != "" {
							call = value
						}
						tnc.in.Send(ctrlMsg{cmd: cmdMyCall, value: call})
					case "ARQBW":
						if (tc.failBWGet && value == "") || (tc.failBWSet && value == "500MAX") {
							tnc.in.Send(ctrlMsg{cmd: cmdFault, value: "bandwidth operation failed"})
							continue
						}
						if value != "" {
							bandwidth = value
						}
						tnc.in.Send(ctrlMsg{cmd: cmdARQBW, value: bandwidth})
					case "ARQCALL":
						if tc.failDial {
							tnc.in.Send(ctrlMsg{cmd: cmdFault, value: "connect failed"})
						} else {
							tnc.in.Send(ctrlMsg{cmd: cmdConnected, value: []string{"N1TEST", "500"}})
						}
					case "DISCONNECT":
						tnc.in.Send(ctrlMsg{cmd: cmdDisconnected})
					default:
						panic("unexpected command: " + cmd)
					}
				}
			}()
			u := &transport.URL{Scheme: "ardop", Target: "N1TEST"}
			if tc.user != "" {
				u.User = url.User(tc.user)
			}
			if tc.withBandwidth {
				u.Params = url.Values{"bw": {"500MAX"}}
			}
			conn, err := tnc.DialURL(u)
			if tc.failDial || tc.rejectOverride || tc.failGet || tc.abortBusy || tc.failBWGet || tc.failBWSet {
				if err == nil {
					t.Error("expected dial error")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if got := conn.LocalAddr().String(); got != tc.want {
					t.Errorf("LocalAddr = %q, want %q", got, tc.want)
				}
				if _, ok := conn.(transport.Flusher); !ok {
					t.Error("connection lost Flusher interface")
				}
				if _, ok := conn.(transport.TxBuffer); !ok {
					t.Error("connection lost TxBuffer interface")
				}
				if err := conn.Close(); err != nil {
					t.Errorf("close: %v", err)
				}
			}
			close(out)
			<-done
			tnc.in.Close()
			close(commands)
			var got []string
			for cmd := range commands {
				got = append(got, cmd)
			}
			joined := strings.Join(got, " | ")
			if tc.failRestore && !strings.Contains(logged.String(), "restore source callsign") {
				t.Errorf("restore error not logged: %s", logged.String())
			}
			if tc.failBWGet || tc.failBWSet {
				if strings.Contains(joined, "ARQCALL") || !strings.Contains(joined, "MYCALL N0CALL-T") || !strings.HasSuffix(joined, "MYCALL N0CALL") {
					t.Errorf("bandwidth failure did not restore callsign: %s", joined)
				}
				return
			}
			if tc.withBandwidth {
				setBW := strings.Index(joined, "ARQBW 500MAX")
				restoreBW := strings.Index(joined, "ARQBW 2000MAX")
				restoreCall := strings.LastIndex(joined, "MYCALL N0CALL")
				if !(setBW >= 0 && setBW < restoreBW) || (tc.user != "" && restoreBW >= restoreCall) {
					t.Errorf("incorrect setting restoration order: %s", joined)
				}
			}
			if tc.abortBusy {
				if strings.Contains(joined, "ARQCALL") || (tc.user != "" && (!strings.Contains(joined, "MYCALL N0CALL-T") || !strings.HasSuffix(joined, "MYCALL N0CALL"))) {
					t.Errorf("busy abort did not restore callsign: %s", joined)
				}
				return
			}
			if tc.rejectOverride || tc.failGet {
				if strings.Contains(joined, "ARQCALL") {
					t.Errorf("dialed after rejected callsign: %s", joined)
				}
				return
			}
			if tc.user != "" && tc.user != "N0CALL" {
				override, dial, restore := -1, -1, -1
				for i, cmd := range got {
					switch {
					case cmd == "MYCALL "+tc.user:
						override = i
					case strings.HasPrefix(cmd, "ARQCALL "):
						dial = i
					case cmd == "MYCALL N0CALL":
						restore = i
					}
				}
				if !(override >= 0 && override < dial && dial < restore) {
					t.Errorf("unexpected callsign sequence: %s", joined)
				}
			}
		})
	}
}

func TestDialURLRejectsInvalidSourceCall(t *testing.T) {
	tnc := &TNC{state: Disconnected}
	u := &transport.URL{Scheme: "ardop", Target: "N1TEST", User: url.User("N0CALL\rDISCONNECT")}
	if _, err := tnc.DialURL(u); err == nil {
		t.Fatal("expected invalid callsign error")
	}
	tnc.state = ISS
	u.User = url.User("N0CALL-T")
	if _, err := tnc.DialURL(u); !errors.Is(err, ErrConnectInProgress) {
		t.Fatalf("busy TNC: got %v, want %v", err, ErrConnectInProgress)
	}
}
