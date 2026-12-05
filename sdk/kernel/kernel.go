// Package kernel calls the FlyButter kernel's own services from a plugin
// worker (kernel >= 0.7.0): sounds, the message center and signals. It is a
// separate package so plugins that do not use it are built without it.
package kernel

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flybutter443/FlyLan/sdk"
)

// Target is the broker target of calls to the kernel itself.
const Target = "@kernel"

// Call invokes a kernel service, such as sounds.ring, messages.sync or signals.emit. Needs kernel >= 0.7.0.
func Call(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	return sdk.CallPlugin(ctx, Target, method, payload)
}

// Ring is a sounds.ring request: the kernel plays the plugin's sound event
// Event (declared in the manifest's contributes.sounds, with the "sounds"
// permission) in every open console page. See the kernel's internal/sounds.
type Ring struct {
	Event string `json:"event"`
	// Key makes the ring idempotent: the same event and key ring once.
	Key string `json:"key,omitempty"`
	// Subject is what the ring is about, e.g. "radar:<instance id>"; a
	// declared wait matches the awaited event on the same subject.
	Subject    string    `json:"subject,omitempty"`
	Title      string    `json:"title,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	OccurredAt time.Time `json:"occurredAt,omitempty"`
	// Waiting holds the ring until the awaited event rings for Subject
	// (when the event declares a wait and the operator left it on).
	Waiting bool `json:"waiting,omitempty"`
}

// RingSound sends r and returns the kernel's verdict: "rung", "held" or
// "duplicate".
func RingSound(ctx context.Context, r Ring) (string, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	out, err := Call(ctx, "sounds.ring", raw)
	if err != nil {
		return "", err
	}
	var res struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(out, &res)
	return res.State, nil
}

// Message is one message-center item of the calling plugin (kernel
// internal/messages). Key identifies it within the plugin; Level is info,
// warn or error; Link is a console path such as "/radar/orders".
type Message struct {
	Key   string     `json:"key"`
	Kind  string     `json:"kind,omitempty"`
	Level string     `json:"level,omitempty"`
	Title string     `json:"title"`
	Body  string     `json:"body,omitempty"`
	Link  string     `json:"link,omitempty"`
	DueAt *time.Time `json:"dueAt,omitempty"`
}

// SyncMessages replaces the plugin's open messages with items: those not in
// items are marked 已处理, ones that come back reopen. Needs the
// messages:publish permission.
func SyncMessages(ctx context.Context, items []Message) error {
	if items == nil {
		items = []Message{}
	}
	return callMessages(ctx, "messages.sync", map[string]any{"items": items})
}

// PublishMessages adds or updates items and leaves the plugin's other
// messages alone.
func PublishMessages(ctx context.Context, items ...Message) error {
	return callMessages(ctx, "messages.publish", map[string]any{"items": items})
}

// ResolveMessages marks the plugin's messages with these keys 已处理.
func ResolveMessages(ctx context.Context, keys ...string) error {
	return callMessages(ctx, "messages.resolve", map[string]any{"keys": keys})
}

func callMessages(ctx context.Context, method string, in any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	_, err = Call(ctx, method, raw)
	return err
}

// Signal wakes the plugins whose manifest "listens" to "<this plugin>:<name>"
// (they get events.handle with that topic). Call it after a change is
// committed; it does not wait for the listeners. A signal is a hint, not
// data: listeners read what changed themselves.
func Signal(ctx context.Context, name string, payload any) error {
	in := map[string]any{"name": name}
	if payload != nil {
		in["payload"] = payload
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	_, err = Call(ctx, "signals.emit", raw)
	return err
}
