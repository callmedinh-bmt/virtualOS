package vnc

import (
	"testing"

	"pgregory.net/rapid"
)

func TestKeysymFromRuneProperties(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		r := rapid.Int32Range(-100, 0x110000+100).Draw(rt, "rune")
		got := KeysymFromRune(r)
		switch {
		case r < 0 || r > 0x10FFFF:
			if got != 0 {
				rt.Fatalf("out of range rune %#x -> %#x, want 0", r, got)
			}
		case r <= 0xFF:
			if got != uint32(r) {
				rt.Fatalf("latin-1 %#x -> %#x", r, got)
			}
		default:
			if got != 0x01000000+uint32(r) {
				rt.Fatalf("unicode %#x -> %#x", r, got)
			}
		}
	})
}

func TestKeysymFromRuneInjectiveOnValidRunes(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		a := rapid.Int32Range(0, 0x10FFFF).Draw(rt, "a")
		b := rapid.Int32Range(0, 0x10FFFF).Draw(rt, "b")
		if a != b && KeysymFromRune(a) == KeysymFromRune(b) {
			rt.Fatalf("runes %#x and %#x share keysym %#x", a, b, KeysymFromRune(a))
		}
	})
}

func TestKeysymFromRuneBoundaries(t *testing.T) {
	for r, want := range map[rune]uint32{
		-1: 0, 0: 0, 'A': 0x41, 0x7f: 0x7f, 0xFF: 0xFF, 0x100: 0x01000100,
		0x20AC: 0x010020AC, 0x10FFFF: 0x0110FFFF, 0x110000: 0, 1 << 30: 0,
	} {
		if got := KeysymFromRune(r); got != want {
			t.Errorf("KeysymFromRune(%#x) = %#x, want %#x", r, got, want)
		}
	}
}
