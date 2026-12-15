package webapp

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
)

const (
	pageWidth  = 1280
	pageHeight = 800

	messageFrame   byte = 0x01
	messageControl byte = 0x02
	messageInput   byte = 0x10

	maxInputBody = 4096
	maxModifiers = 15
)

var errInvalidInput = errors.New("invalid input message")

type inputMessage struct {
	Type      string  `json:"type"`
	Action    string  `json:"action"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	Button    string  `json:"button"`
	DeltaX    float64 `json:"deltaX"`
	DeltaY    float64 `json:"deltaY"`
	Key       string  `json:"key"`
	Code      string  `json:"code"`
	KeyCode   int64   `json:"keyCode"`
	Text      string  `json:"text"`
	Modifiers int64   `json:"modifiers"`
}

func writeMessage(w io.Writer, messageType byte, body []byte) error {
	out := make([]byte, 5+len(body))
	binary.BigEndian.PutUint32(out, uint32(len(body)+1))
	out[4] = messageType
	copy(out[5:], body)
	_, err := w.Write(out)
	return err
}

func readInput(r io.Reader) (inputMessage, error) {
	var message inputMessage
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return message, err
	}
	length := binary.BigEndian.Uint32(header[:4])
	if length < 2 || length > maxInputBody+1 {
		return message, fmt.Errorf("%w: length %d", errInvalidInput, length)
	}
	if header[4] != messageInput {
		return message, fmt.Errorf("%w: type 0x%02x", errInvalidInput, header[4])
	}
	body := make([]byte, length-1)
	if _, err := io.ReadFull(r, body); err != nil {
		return message, err
	}
	// The body can hold what the user typed, so it stays out of the error.
	if err := json.Unmarshal(body, &message); err != nil {
		return message, fmt.Errorf("%w: not valid JSON", errInvalidInput)
	}
	if !message.valid() {
		return message, fmt.Errorf("%w: unexpected fields", errInvalidInput)
	}
	return message, nil
}

func (m inputMessage) valid() bool {
	if m.Modifiers < 0 || m.Modifiers > maxModifiers {
		return false
	}
	onPage := m.X >= 0 && m.X <= pageWidth && m.Y >= 0 && m.Y <= pageHeight
	switch m.Type {
	case "mouse":
		return onPage && slices.Contains([]string{"down", "up", "move"}, m.Action) && slices.Contains([]string{"left", "middle", "right"}, m.Button)
	case "scroll":
		return onPage
	case "key":
		return m.Action == "down" || m.Action == "up"
	case "navigate":
		return slices.Contains([]string{"back", "forward", "reload", "home"}, m.Action)
	}
	return false
}
