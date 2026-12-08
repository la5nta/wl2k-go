package ardop

import (
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestOpenTCPClosesControlWhenDataConnectionFails(t *testing.T) {
	var ln net.Listener
	for i := 0; i < 50; i++ {
		candidate, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, portStr, _ := net.SplitHostPort(candidate.Addr().String())
		port, _ := strconv.Atoi(portStr)
		if strings.HasSuffix(portStr, "9") {
			candidate.Close()
			continue
		}
		other, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port+1))
		if err != nil {
			candidate.Close()
			continue
		}
		other.Close()
		ln = candidate
		break
	}
	if ln == nil {
		t.Skip("could not reserve suitable local ports")
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); accepted <- c }()
	if _, err := OpenTCP(ln.Addr().String(), "N0CALL", "AA00"); err == nil {
		t.Fatal("expected data-port error")
	}
	c := <-accepted
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	_, err := c.Read(b[:])
	if err != io.EOF {
		t.Fatalf("control connection was not closed: %v", err)
	}
}

func TestShutdownClosesDataConnection(t *testing.T) {
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client, err := net.DialTCP("tcp", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	peer, err := ln.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	ctrl, ctrlPeer := net.Pipe()
	defer ctrlPeer.Close()
	tnc := newTNC(ctrl, client)
	tnc.isTCP = true
	if err := tnc.runControlLoop(); err != nil {
		t.Fatal(err)
	}
	tnc.close()
	peer.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	if _, err := peer.Read(b[:]); err != io.EOF {
		t.Fatalf("data connection was not closed: %v", err)
	}
}

func TestHeardHistoryBounded(t *testing.T) {
	tnc := &TNC{heard: make(map[string]time.Time)}
	base := time.Now()
	for i := 0; i < 1025; i++ {
		tnc.recordHeard(fmt.Sprint(i), base.Add(time.Duration(i)*time.Second))
	}
	heard := tnc.Heard()
	if len(heard) != 1024 {
		t.Fatalf("got %d stations", len(heard))
	}
	if _, ok := heard["0"]; ok {
		t.Fatal("oldest entry was not evicted")
	}
	delete(heard, "1")
	if _, ok := tnc.Heard()["1"]; !ok {
		t.Fatal("Heard exposed internal map")
	}
}
