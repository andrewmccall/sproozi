//go:build linux || darwin

package nativepty_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/nativepty"
)

// While the supervisor types, a person's keys are refused as busy, which
// their client repeats, so nothing lands between the supervisor's.
func TestComposeHoldsAPersonsKeysBack(t *testing.T) {
	s := start(t, "stty -echo; printf ready; while read -r line; do printf '<%s>' \"$line\"; done", 0, time.Time{})
	a := attach(t, s, 0)
	until(t, a, "ready")
	err := s.Compose(func(typist *nativepty.Typist) error {
		if err := typist.Send("super"); err != nil {
			return err
		}
		if _, err := a.Write([]byte("person\n")); !errors.Is(err, nativepty.ErrInputBusy) {
			t.Errorf("a person's keys during the supervisor's: %v", err)
		}
		if err := s.Compose(func(*nativepty.Typist) error { return nil }); !errors.Is(err, nativepty.ErrInputBusy) {
			t.Errorf("two at once: %v", err)
		}
		if err := typist.Send("visor\n"); err != nil {
			return err
		}
		shown, err := typist.Expect(t.Context(), 3*time.Second, func(out []byte) bool {
			return strings.Contains(string(out), "<supervisor>")
		})
		if !shown {
			t.Error("the supervisor's line was broken up")
		}
		if shown, _ = typist.Expect(t.Context(), 50*time.Millisecond, func(out []byte) bool {
			return strings.Contains(string(out), "ready")
		}); shown {
			t.Error("output before the last keys counted")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Write([]byte("person\n")); err != nil {
		t.Fatal(err)
	}
	until(t, a, "<person>")
}

// A stop gates input without waiting for the supervisor's typing to end.
func TestAGatedTerminalRefusesTheSupervisorsKeys(t *testing.T) {
	s := start(t, "while :; do sleep 1; done", 0, time.Time{})
	err := s.Compose(func(typist *nativepty.Typist) error {
		s.GateInput()
		return typist.Send("\r")
	})
	if !errors.Is(err, nativepty.ErrGated) {
		t.Fatalf("keys after the gate: %v", err)
	}
}
