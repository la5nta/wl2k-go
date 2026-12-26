package ardop

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/la5nta/wl2k-go/transport"
)

func TestCancellationPreventsLaterConnect(t *testing.T) {
	in := newBroadcaster()
	out := make(chan string)
	firstQuery := make(chan struct{})
	release := make(chan struct{})
	arq := make(chan struct{})
	lastQuery := make(chan struct{})
	peerDone := make(chan struct{})
	tnc := &TNC{state: Disconnected, in: in, out: out, dataOut: make(chan []byte), dataIn: make(chan []byte)}
	go func() {
		defer close(peerDone)
		call := "N0CALL"
		first := true
		connected := false
		for cmd := range out {
			key, value, _ := strings.Cut(cmd, " ")
			switch key {
			case "ARQBW":
				if value == "" && first {
					first = false
					close(firstQuery)
					<-release
				}
				if value == "" {
					value = "2000MAX"
				}
				in.Send(ctrlMsg{cmd: cmdARQBW, value: value})
			case "MYCALL":
				if value != "" {
					call = value
				}
				in.Send(ctrlMsg{cmd: cmdMyCall, value: call})
				if value == "" && connected {
					close(lastQuery)
				}
			case "ARQCALL":
				connected = true
				close(arq)
				in.Send(ctrlMsg{cmd: cmdConnected, value: []string{"N1TEST", "500"}})
			}
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	dialDone := make(chan error, 1)
	go func() {
		_, err := tnc.DialURLContext(ctx, &transport.URL{Scheme: "ardop", Target: "N1TEST", Params: url.Values{"bw": {"500MAX"}}})
		dialDone <- err
	}()
	select {
	case <-firstQuery:
	case <-time.After(time.Second):
		t.Fatal("dial did not query the callsign")
	}
	cancel()
	select {
	case err := <-dialDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not return")
	}
	close(release)
	select {
	case <-arq:
		t.Error("ARDOP connection was started after cancellation returned")
	case <-time.After(250 * time.Millisecond):
	}
	select {
	case <-lastQuery:
	case <-time.After(time.Second):
	}
	close(out)
	<-peerDone
	in.Close()
}
