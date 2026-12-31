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
	"context"

	inet "github.com/tochemey/goakt/v4/internal/net"
)

// Envelope is a message on its way to an actor. A mailbox stores the envelope it
// gets from Enqueue and returns it from Dequeue as it is. The turn then makes the
// ReceiveContext the handler sees from it.
//
// It is four words on purpose. The compiler keeps a struct of up to four words in
// registers and copies a larger one through memory, which a send and a turn would
// do for every message.
type Envelope struct {
	// message is the payload, or a *routedMessage around it when the runtime has
	// more to carry than the sender and the context.
	message any
	// sender is the actor that sent the message.
	sender *PID
	// ctx points to the context the message was sent with, and is nil for
	// context.Background. A context.Context takes two words, a pointer to it one.
	ctx *context.Context
}

// Message returns the message being delivered.
func (x Envelope) Message() any {
	if routed, ok := x.message.(*routedMessage); ok {
		return routed.message
	}

	return x.message
}

// newAskEnvelope returns the envelope of an Ask that expires at deadline, and the
// channel its reply arrives on.
func newAskEnvelope(ctx context.Context, sender *PID, message any, deadline int64) (Envelope, chan any) {
	response := getResponseChannel()
	routed := newRoutedMessage(message)
	routed.response = response
	routed.deadline = deadline
	return Envelope{message: routed, sender: sender, ctx: contextPointer(ctx)}, response
}

// newTellEnvelope returns the envelope of a one-way message. The message outlives
// the send, so a cancelable ctx is detached from its cancellation.
func newTellEnvelope(ctx context.Context, sender *PID, message any) Envelope {
	if ctx == context.Background() {
		return Envelope{message: message, sender: sender}
	}

	if ctx.Done() != nil {
		ctx = context.WithoutCancel(ctx)
	}

	return Envelope{message: message, sender: sender, ctx: allocateContext(ctx)}
}

// envelopeOf returns an envelope that carries the message of received again, with
// ctx, for a stash or a forward. It keeps the reply route of the original: the
// asker's response channel, or the metadata of an async request, and the moment the
// asker stops waiting.
//
// The right to answer an Ask moves with its channel: received can no longer reply,
// and the message sent again can only if nobody has yet. At most one reply is ever
// written to a channel, which is what lets Ask return the channel to its pool once
// that reply is in hand.
//
// It does not carry the credit of a remote message, which was released when the
// message left the mailbox, and does not mark it as remote: it is sent by an
// actor's turn, not by the connection's inbound dispatcher.
func envelopeOf(ctx context.Context, received *ReceiveContext) Envelope {
	if received.response == nil && received.requestID == "" && received.deadline == 0 {
		return Envelope{message: received.message, sender: received.sender, ctx: contextPointer(ctx)}
	}

	routed := newRoutedMessage(received.message)
	if received.response != nil {
		routed.response = received.response
		routed.responded = received.responseClosed.Swap(true)
	}

	routed.requestID = received.requestID
	routed.requestReplyTo = received.requestReplyTo
	routed.deadline = received.deadline
	return Envelope{message: routed, sender: received.sender, ctx: contextPointer(ctx)}
}

// fromRemote marks the message as one that arrived over remoting, holding hold,
// which is nil on a path without flow control.
func (x Envelope) fromRemote(hold *inet.CreditShare) Envelope {
	routed, ok := x.message.(*routedMessage)
	if !ok {
		routed = newRoutedMessage(x.message)
		x.message = routed
	}

	routed.remote = true
	routed.remoteHold = hold
	return x
}

// context returns the context the message was sent with.
func (x Envelope) context() context.Context {
	if x.ctx == nil {
		return context.Background()
	}

	return *x.ctx
}

// isRemote reports whether the message arrived over remoting.
func (x Envelope) isRemote() bool {
	routed, ok := x.message.(*routedMessage)
	return ok && routed.remote
}

// discard releases what a message that no actor will handle holds: the credit of a
// remote one. The envelope must not be used afterwards.
func (x Envelope) discard() {
	routed, ok := x.message.(*routedMessage)
	if !ok {
		return
	}

	routed.remoteHold.Release()
	routed.recycle()
}

// contextPointer returns what an Envelope holds for ctx: nil for
// context.Background, so that a message sent with it allocates nothing.
func contextPointer(ctx context.Context) *context.Context {
	if ctx == context.Background() {
		return nil
	}

	return allocateContext(ctx)
}

// allocateContext returns a pointer to a copy of ctx. It is apart from
// contextPointer, and never inlined into it, because taking the address of a
// parameter allocates it on every call, whichever branch is taken.
//
//go:noinline
func allocateContext(ctx context.Context) *context.Context {
	return &ctx
}
