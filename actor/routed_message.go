// MIT License
//
// Copyright (c) 2022-2026 GoAkt Team
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package actor

import (
	"sync"

	"github.com/tochemey/goakt/v4/internal/commands"
	inet "github.com/tochemey/goakt/v4/internal/net"
)

// routedMessages holds the routedMessage values no message is using.
var routedMessages = sync.Pool{New: func() any { return new(routedMessage) }}

// routedMessage is a message with the route it came by or the route its reply
// takes. It goes in the place of the message in the Envelope of an Ask, of a remote
// message, and of one that keeps the reply route of the message it was forwarded or
// stashed from. The turn takes it apart into the ReceiveContext it gives the
// handler.
type routedMessage struct {
	// message is the payload.
	message any
	// response is the channel an Ask waits on, nil for any other message.
	response chan any
	// responded reports that the reply to response was already sent.
	responded bool
	// requestID and requestReplyTo are the reply route of an async request.
	requestID      string
	requestReplyTo *commands.AsyncReplyTo
	// deadline is the moment the sender of an Ask stops waiting (see
	// ReceiveContext.deadline).
	deadline int64
	// remoteHold is the flow-control credit held for a remote message (see
	// ReceiveContext.remoteHold).
	remoteHold *inet.CreditShare
	// remote reports that the message arrived over remoting. Its producer is then
	// the connection's inbound dispatcher, which must never wait on one actor's
	// mailbox: a BoundedMailbox refuses such a message when it is full instead of
	// blocking, as it does for a local sender. remoteHold cannot stand in for it,
	// because an ask, a chunked message or a lease-less path delivers without a
	// hold.
	remote bool
}

// newRoutedMessage returns a routedMessage for message with no route set.
func newRoutedMessage(message any) *routedMessage {
	routed := routedMessages.Get().(*routedMessage)
	routed.message = message
	return routed
}

// recycle clears the routedMessage and gives it back for another message.
func (x *routedMessage) recycle() {
	*x = routedMessage{}
	routedMessages.Put(x)
}
