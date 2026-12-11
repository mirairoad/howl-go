package jobs

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"
)

// JobFinishedChannel is the channel a Hound publishes job-finished events on
// when it is given a Broker.
const JobFinishedChannel = "hound:job.finished"

// publishTimeout bounds a publish nobody is waiting on. Publish returns
// before the write, so without a bound a hung connection would collect one
// goroutine per finished job.
const publishTimeout = 5 * time.Second

// Broker is pub/sub, and deliberately not jobs:
//
//	Broker — events to whoever is listening right now. No persistence, no
//	         retry, no replay. A subscriber that was down missed it.
//	Hound  — durable work. Survives a crash, retries, is reaped.
//
// The two do not overlap; choose per use, not per project. A Hound takes a
// Broker so that EmitAndWait and OnJobFinished see jobs finished by another
// process.
//
// The Redis subscription is reference-counted: the first listener on a
// channel subscribes it, the last one leaving unsubscribes it.
type Broker struct {
	pub PubSub
	sub PubSub

	mu         sync.Mutex
	listeners  map[string]map[*brokerListener]struct{}
	dispatcher bool
}

type brokerListener struct{ fn func(json.RawMessage) }

// NewBroker returns a broker that publishes on pub. The subscriber is
// pub.Duplicate() when pub can make one — a Redis connection that has
// subscribed can run nothing else — and pub itself otherwise.
func NewBroker(pub PubSub) *Broker {
	sub := pub
	if d, ok := pub.(Duplicator); ok {
		sub = d.Duplicate()
	}
	return NewBrokerWith(pub, sub)
}

// NewBrokerWith takes the subscriber explicitly.
func NewBrokerWith(pub, sub PubSub) *Broker {
	return &Broker{pub: pub, sub: sub, listeners: map[string]map[*brokerListener]struct{}{}}
}

// Publish is fire-and-forget. A payload that will not marshal and a
// transport that fails are both dropped without a word: the broker must never
// poison the write path that called it. Delivery that matters belongs to a
// job.
func (b *Broker) Publish(channel string, payload any) {
	message, err := json.Marshal(payload)
	if err != nil {
		return
	}
	go func() {
		defer func() { _ = recover() }()
		ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
		defer cancel()
		_ = b.pub.Publish(ctx, channel, string(message))
	}()
}

// Subscribe calls fn with each message on channel, as raw JSON, and returns
// the function that stops it. A message that is not JSON is somebody else's,
// and is ignored.
func (b *Broker) Subscribe(channel string, fn func(payload json.RawMessage)) func() {
	l := &brokerListener{fn: fn}

	b.mu.Lock()
	if !b.dispatcher {
		b.dispatcher = true
		b.sub.OnMessage(b.dispatch)
	}
	set, ok := b.listeners[channel]
	if !ok {
		set = map[*brokerListener]struct{}{}
		b.listeners[channel] = set
	}
	set[l] = struct{}{}
	b.mu.Unlock()

	if !ok {
		// A subscribe that fails leaves the listener registered: the
		// transport resubscribes when it comes back.
		_ = b.sub.Subscribe(channel)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			set := b.listeners[channel]
			delete(set, l)
			last := set != nil && len(set) == 0
			if last {
				delete(b.listeners, channel)
			}
			b.mu.Unlock()
			if last {
				_ = b.sub.Unsubscribe(channel)
			}
		})
	}
}

func (b *Broker) dispatch(channel, message string) {
	b.mu.Lock()
	set := b.listeners[channel]
	fns := make([]func(json.RawMessage), 0, len(set))
	for l := range set {
		fns = append(fns, l.fn)
	}
	b.mu.Unlock()
	if len(fns) == 0 || !json.Valid([]byte(message)) {
		return
	}
	for _, fn := range fns {
		callBrokerListener(fn, json.RawMessage(message))
	}
}

// callBrokerListener keeps one listener's panic from costing the others
// their message.
func callBrokerListener(fn func(json.RawMessage), payload json.RawMessage) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("[hound] broker listener error", "panic", r)
		}
	}()
	fn(payload)
}
