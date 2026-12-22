package nest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Trigger is what the camera saw. The values double as filename suffixes.
type Trigger string

const (
	Doorbell Trigger = "doorbell"
	Person   Trigger = "person"
	Motion   Trigger = "motion"
	Sound    Trigger = "sound"
	Manual   Trigger = "manual"
)

var eventTypes = map[string]Trigger{
	"sdm.devices.events.DoorbellChime.Chime": Doorbell,
	"sdm.devices.events.CameraPerson.Person": Person,
	"sdm.devices.events.CameraMotion.Motion": Motion,
	"sdm.devices.events.CameraSound.Sound":   Sound,
}

// Rank orders triggers by how interesting they are: a clip that starts on motion and then
// sees a person is filed as a person clip.
func (t Trigger) Rank() int {
	switch t {
	case Doorbell:
		return 4
	case Person:
		return 3
	case Motion:
		return 2
	case Sound:
		return 1
	}
	return 0
}

type Event struct {
	Device  string // same as Camera.ID
	Trigger Trigger
	At      time.Time
}

// ParseEvent reads one Pub/Sub message body. A message can hold several events, or none
// (setting changes, devices being renamed, and so on).
func ParseEvent(data []byte) ([]Event, error) {
	var m struct {
		Timestamp time.Time `json:"timestamp"`
		Update    struct {
			Name   string                     `json:"name"`
			Events map[string]json.RawMessage `json:"events"`
		} `json:"resourceUpdate"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	var out []Event
	for name := range m.Update.Events {
		if t, ok := eventTypes[name]; ok {
			out = append(out, Event{Device: m.Update.Name, Trigger: t, At: m.Timestamp})
		}
	}
	return out, nil
}

// about names what a message reports, without its contents.
func about(data []byte) string {
	var m struct {
		Update struct {
			Events map[string]json.RawMessage `json:"events"`
			Traits map[string]json.RawMessage `json:"traits"`
		} `json:"resourceUpdate"`
	}
	_ = json.Unmarshal(data, &m)
	var names []string
	for _, all := range []map[string]json.RawMessage{m.Update.Events, m.Update.Traits} {
		for n := range all {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}

// Pull waits for the next events and acknowledges them. It returns empty when nothing
// happened for a while, so call it in a loop.
func (c *Client) Pull(ctx context.Context) ([]Event, error) {
	var r struct {
		Messages []struct {
			AckID   string `json:"ackId"`
			Message struct {
				Data string `json:"data"`
			} `json:"message"`
		} `json:"receivedMessages"`
	}
	base := c.PubSubURL + "/" + c.cfg.Subscription
	err := c.call(ctx, time.Minute, http.MethodPost, base+":pull", map[string]any{"maxMessages": 20}, &r)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, nil // nothing happened
	}
	if err != nil {
		return nil, err
	}
	var evs []Event
	var acks []string
	for _, m := range r.Messages {
		acks = append(acks, m.AckID)
		b, err := base64.StdEncoding.DecodeString(m.Message.Data)
		if err != nil {
			continue
		}
		e, err := ParseEvent(b)
		if err == nil {
			evs = append(evs, e...)
		}
		if len(e) == 0 && c.Log != nil { // so that silence can be told from messages of no use
			c.Log.Debug("message without a camera event", "about", about(b), "err", err)
		}
	}
	if len(acks) > 0 {
		// A failed ack only means the message comes again; it lands in the same recording.
		_ = c.call(ctx, 10*time.Second, http.MethodPost, base+":acknowledge", map[string]any{"ackIds": acks}, nil)
	}
	return evs, nil
}
