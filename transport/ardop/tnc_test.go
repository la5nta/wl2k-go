// Copyright 2026 Martin Hebnes Pedersen (LA5NTA). All rights reserved.
// Use of this source code is governed by the MIT-license that can be
// found in the LICENSE file.

package ardop

import (
	"io"
	"sync"
	"testing"
)

type nopReadWriteCloser struct{}

func (nopReadWriteCloser) Read(p []byte) (n int, err error)  { return 0, io.EOF }
func (nopReadWriteCloser) Write(p []byte) (n int, err error) { return len(p), nil }
func (nopReadWriteCloser) Close() error                      { return nil }

func TestTNCCloseConcurrent(t *testing.T) {
	tnc := &TNC{
		in:      newBroadcaster(),
		out:     make(chan string),
		dataOut: make(chan []byte),
		ctrl:    nopReadWriteCloser{},
	}

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tnc.close()
		}()
	}
	wg.Wait()

	if !tnc.closed {
		t.Error("tnc.closed not set after close")
	}
}

type recordingPTT struct {
	mu    sync.Mutex
	calls []bool
}

func (p *recordingPTT) SetPTT(on bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, on)
	return nil
}

// If the TNC goes away while it has the radio keyed, no PTT FALSE will
// arrive: closing the TNC must release PTT itself, once.
func TestTNCCloseReleasesPTT(t *testing.T) {
	ptt := &recordingPTT{}
	tnc := &TNC{
		in:      newBroadcaster(),
		out:     make(chan string),
		dataOut: make(chan []byte),
		ctrl:    nopReadWriteCloser{},
	}
	tnc.SetPTT(ptt)
	ptt.SetPTT(true) // keyed by a PTT TRUE from the TNC

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tnc.close()
		}()
	}
	wg.Wait()

	if got := ptt.calls; len(got) != 2 || got[0] != true || got[1] != false {
		t.Errorf("PTT calls = %v, want [true false]", got)
	}
}
