package webapp

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	return message, message.validate()
}

func (m inputMessage) validate() error {
	if m.Modifiers < 0 || m.Modifiers > maxModifiers {
		return fmt.Errorf("%w: modifiers out of range", errInvalidInput)
	}
	switch m.Type {
	case "mouse":
		if m.Action != "down" && m.Action != "up" && m.Action != "move" {
			return fmt.Errorf("%w: unknown mouse action", errInvalidInput)
		}
		if m.Button != "left" && m.Button != "middle" && m.Button != "right" {
			return fmt.Errorf("%w: unknown mouse button", errInvalidInput)
		}
		return m.validatePosition()
	case "scroll":
		return m.validatePosition()
	case "key":
		if m.Action != "down" && m.Action != "up" {
			return fmt.Errorf("%w: unknown key action", errInvalidInput)
		}
		return nil
	case "navigate":
		if m.Action != "back" && m.Action != "forward" && m.Action != "reload" && m.Action != "home" {
			return fmt.Errorf("%w: unknown navigation", errInvalidInput)
		}
		return nil
	default:
		return fmt.Errorf("%w: unknown type", errInvalidInput)
	}
}

func (m inputMessage) validatePosition() error {
	if m.X < 0 || m.X > pageWidth || m.Y < 0 || m.Y > pageHeight {
		return fmt.Errorf("%w: position outside the page", errInvalidInput)
	}
	return nil
}
