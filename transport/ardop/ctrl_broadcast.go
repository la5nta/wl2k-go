// Copyright 2015 Martin Hebnes Pedersen (LA5NTA). All rights reserved.
// Use of this source code is governed by the MIT-license that can be
// found in the LICENSE file.

package ardop

import (
	"context"
	"log"
	"time"
)

type receiver interface {
	sendChan() chan<- ctrlMsg
	doneChan() <-chan struct{}
}

type StateReceiver struct {
	cs   <-chan State
	msgs chan ctrlMsg
	done chan struct{}
}

func (r StateReceiver) States() <-chan State {
	return r.cs
}

func (r StateReceiver) Close() {
	close(r.done)
}

func (r StateReceiver) sendChan() chan<- ctrlMsg {
	return r.msgs
}

func (r StateReceiver) doneChan() <-chan struct{} {
	return r.done
}

type rawReceiver struct {
	msgs chan ctrlMsg  // read from this to receive broadcasts
	done chan struct{} // close this to unregister
	wake chan<- struct{}
}

func (r rawReceiver) Msgs() <-chan ctrlMsg {
	return r.msgs
}

func (r rawReceiver) Close() {
	close(r.done)
	if r.wake != nil {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
}

func (r rawReceiver) sendChan() chan<- ctrlMsg {
	return r.msgs
}

func (r rawReceiver) doneChan() <-chan struct{} {
	return r.done
}

type broadcaster struct {
	msgs     chan ctrlMsg  // send on this will broadcast
	register chan receiver // send on this will register
	wake     chan struct{} // coalesced requests to remove canceled dial listeners
	done     chan struct{}
}

func newBroadcaster() broadcaster {
	receivers := make([]receiver, 0, 1)

	b := broadcaster{
		msgs:     make(chan ctrlMsg),
		register: make(chan receiver),
		wake:     make(chan struct{}, 1),
		done:     make(chan struct{}),
	}

	go func() {
		defer close(b.done)
		defer func() {
			for _, r := range receivers {
				close(r.sendChan())
			}
			receivers = nil
		}()

		for {
			select {
			case r := <-b.register:
				receivers = append(receivers, r)
			case <-b.wake:
				for i := 0; i < len(receivers); {
					select {
					case <-receivers[i].doneChan():
						close(receivers[i].sendChan())
						receivers = append(receivers[:i], receivers[i+1:]...)
					default:
						i++
					}
				}
			case msg, ok := <-b.msgs:
				if !ok {
					return
				}
				for i := 0; i < len(receivers); i++ {
					r := receivers[i]
					select {
					case <-r.doneChan():
						// the receiver is done, remove it
						close(r.sendChan())
						receivers = append(receivers[:i], receivers[i+1:]...)
						i-- //REVIEW this
					case r.sendChan() <- msg:
						// Message sent
					case <-time.After(500 * time.Millisecond): // This is a hack - some of the clients don't close properly
						if debugEnabled() {
							log.Println("Receiver timeout!")
						}
						close(r.sendChan())
						receivers = append(receivers[:i], receivers[i+1:]...)
						i-- //REVIEW this
					}
				}
			}
		}
	}()

	return b
}

func (b *broadcaster) Listen() rawReceiver {
	r := rawReceiver{
		msgs: make(chan ctrlMsg, 3),
		done: make(chan struct{}),
	}
	b.register <- r
	return r
}

func (b *broadcaster) listenDial(ctx context.Context) (rawReceiver, error) {
	r := rawReceiver{msgs: make(chan ctrlMsg, 3), done: make(chan struct{}), wake: b.wake}
	select {
	case <-ctx.Done():
		return rawReceiver{}, ctx.Err()
	case <-b.done:
		return rawReceiver{}, ErrTNCClosed
	case b.register <- r:
		return r, nil
	}
}

func (b *broadcaster) ListenState() StateReceiver {
	cs := make(chan State)
	r := StateReceiver{
		msgs: make(chan ctrlMsg),
		done: make(chan struct{}),
		cs:   cs,
	}
	go func() {
		for msg := range r.msgs {
			if msg.cmd == cmdNewState {
				cs <- msg.State()
			}
		}
		close(cs)
	}()
	b.register <- r
	return r
}

func (b *broadcaster) Send(msg ctrlMsg) {
	b.msgs <- msg
}

func (b *broadcaster) Close() {
	close(b.msgs)
}
