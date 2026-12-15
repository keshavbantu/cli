package webapp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

func encodeInput(messageType byte, body string) []byte {
	var out bytes.Buffer
	_ = writeMessage(&out, messageType, []byte(body))
	return out.Bytes()
}

func TestReadInput_AcceptsContractMessages(t *testing.T) {
	for _, body := range []string{
		`{"type":"mouse","action":"down","x":0,"y":800,"button":"left","modifiers":15}`,
		`{"type":"scroll","x":1280,"y":0,"deltaX":0,"deltaY":-120}`,
		`{"type":"key","action":"up","key":"a","code":"KeyA","keyCode":65,"text":"a","modifiers":0}`,
		`{"type":"navigate","action":"back"}`,
	} {
		if _, err := readInput(bytes.NewReader(encodeInput(messageInput, body))); err != nil {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestReadInput_RejectsEverythingElse(t *testing.T) {
	huge := make([]byte, 5)
	binary.BigEndian.PutUint32(huge, 10<<20)
	huge[4] = messageInput
	cases := map[string][]byte{
		"broken JSON":        encodeInput(messageInput, `{"type":`),
		"wrong field type":   encodeInput(messageInput, `{"type":"mouse","action":"down","x":"1","y":1,"button":"left"}`),
		"unknown type":       encodeInput(messageInput, `{"type":"paste"}`),
		"raw CDP":            encodeInput(messageInput, `{"id":1,"method":"Runtime.evaluate","params":{"expression":"1"}}`),
		"negative position":  encodeInput(messageInput, `{"type":"mouse","action":"move","x":-1,"y":1,"button":"left"}`),
		"off the page":       encodeInput(messageInput, `{"type":"scroll","x":1,"y":801}`),
		"unknown button":     encodeInput(messageInput, `{"type":"mouse","action":"down","x":1,"y":1,"button":"back"}`),
		"unknown navigation": encodeInput(messageInput, `{"type":"navigate","action":"https://example.com"}`),
		"bad modifiers":      encodeInput(messageInput, `{"type":"key","action":"down","key":"a","modifiers":16}`),
		"gateway's own type": encodeInput(messageFrame, `{}`),
		"over 4 KB":          encodeInput(messageInput, `{"type":"key","action":"down","key":"`+strings.Repeat("a", maxInputBody)+`"}`),
		"10 MB":              huge,
	}
	for name, raw := range cases {
		if _, err := readInput(bytes.NewReader(raw)); !errors.Is(err, errInvalidInput) {
			t.Errorf("%s: err = %v, want errInvalidInput", name, err)
		}
	}
}

func TestKeyAllowed(t *testing.T) {
	cases := []struct {
		name    string
		message inputMessage
		command string
		allowed bool
	}{
		{"letter", inputMessage{Key: "a", Text: "a"}, "", true},
		{"accented letter", inputMessage{Key: "é", Text: "é"}, "", true},
		{"enter", inputMessage{Key: "Enter", Text: "\r"}, "", true},
		{"select all on a Mac", inputMessage{Key: "a", Modifiers: modifierMeta}, "selectAll", true},
		{"select all elsewhere", inputMessage{Key: "a", Modifiers: modifierCtrl}, "selectAll", true},
		{"at sign with AltGr", inputMessage{Key: "@", Text: "@", Modifiers: modifierCtrl | modifierAlt}, "", true},
		{"address bar", inputMessage{Key: "l", Modifiers: modifierCtrl}, "", false},
		{"new tab", inputMessage{Key: "t", Modifiers: modifierCtrl}, "", false},
		{"print", inputMessage{Key: "p", Modifiers: modifierCtrl}, "", false},
		{"save", inputMessage{Key: "s", Modifiers: modifierMeta}, "", false},
		{"dev tools", inputMessage{Key: "I", Modifiers: modifierCtrl | 8}, "", false},
		{"F12", inputMessage{Key: "F12"}, "", false},
	}
	for _, c := range cases {
		if command, allowed := keyAllowed(c.message); command != c.command || allowed != c.allowed {
			t.Errorf("%s: got %q, %v", c.name, command, allowed)
		}
	}
}
