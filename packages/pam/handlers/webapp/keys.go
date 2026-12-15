package webapp

import "unicode/utf8"

const (
	modifierAlt  = 1
	modifierCtrl = 2
	modifierMeta = 4
)

var namedKeys = map[string]bool{
	"Enter": true, "Tab": true, "Backspace": true, "Delete": true, "Escape": true,
	"ArrowUp": true, "ArrowDown": true, "ArrowLeft": true, "ArrowRight": true,
	"Home": true, "End": true, "PageUp": true, "PageDown": true,
	"Shift": true, "Control": true, "Alt": true, "Meta": true, "CapsLock": true, "Dead": true,
}

var navigationKeys = map[string]bool{
	"Backspace": true, "Delete": true, "ArrowUp": true, "ArrowDown": true, "ArrowLeft": true, "ArrowRight": true,
	"Home": true, "End": true, "Shift": true, "Control": true, "Alt": true, "Meta": true,
}

// Sent as editing commands because the user's Cmd or Ctrl may not be the one the gateway's OS expects.
var editingCommands = map[string]string{
	"a": "selectAll", "c": "copy", "v": "paste", "x": "cut", "z": "undo", "y": "redo",
}

func keyAllowed(m inputMessage) (command string, ok bool) {
	shortcut := m.Modifiers&(modifierCtrl|modifierMeta) != 0
	// AltGr arrives as Ctrl+Alt on Windows and types a character.
	typesCharacter := utf8.RuneCountInString(m.Text) == 1 && m.Modifiers&modifierAlt != 0
	if shortcut && !typesCharacter {
		if command, found := editingCommands[m.Key]; found {
			return command, true
		}
		return "", navigationKeys[m.Key]
	}
	return "", namedKeys[m.Key] || utf8.RuneCountInString(m.Key) == 1
}
