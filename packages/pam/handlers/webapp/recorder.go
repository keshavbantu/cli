package webapp

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/Infisical/infisical-merge/packages/pam/session"
)

type eventLogger interface {
	LogSessionEvent(event session.SessionEvent) error
}

// Wire envelopes carried inside SessionEvent.Data for ChannelType=web.
type eventHeader struct {
	Type      string `json:"type"`
	ElapsedNs int64  `json:"elapsedNs"`
}

func (h *eventHeader) stamp(elapsed time.Duration) { h.ElapsedNs = int64(elapsed) }

type frameEvent struct {
	eventHeader
	Payload []byte `json:"payload"`
}

type mouseEvent struct {
	eventHeader
	Action string  `json:"action"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Button string  `json:"button"`
}

type scrollEvent struct {
	eventHeader
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	DeltaX float64 `json:"deltaX"`
	DeltaY float64 `json:"deltaY"`
}

type keyEvent struct {
	eventHeader
	Action string `json:"action"`
	Key    string `json:"key,omitempty"`
	Code   string `json:"code,omitempty"`
	Masked bool   `json:"masked,omitempty"`
}

type navigationEvent struct {
	eventHeader
	URL string `json:"url"`
}

type navigateEvent struct {
	eventHeader
	Action string `json:"action"`
}

type stampedEvent interface{ stamp(elapsed time.Duration) }

type recorder struct {
	mu     sync.Mutex
	logger eventLogger
	start  time.Time
}

// record returns once the event is on disk, so a caller can act on it knowing it was saved.
func (r *recorder) record(event stampedEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	elapsed := time.Since(r.start)
	event.stamp(elapsed)
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return r.logger.LogSessionEvent(session.SessionEvent{
		Timestamp:   time.Now(),
		EventType:   session.SessionEventWeb,
		ChannelType: session.SessionChannelWeb,
		Data:        data,
		ElapsedTime: elapsed.Seconds(),
	})
}
