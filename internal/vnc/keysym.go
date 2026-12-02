package vnc

// Hằng keysym X11 dùng cho KeyEvent của giao thức RFB.
const (
	KeyBackSpace uint32 = 0xff08
	KeyTab       uint32 = 0xff09
	KeyReturn    uint32 = 0xff0d
	KeyEscape    uint32 = 0xff1b
	KeyInsert    uint32 = 0xff63
	KeyDelete    uint32 = 0xffff
	KeyHome      uint32 = 0xff50
	KeyLeft      uint32 = 0xff51
	KeyUp        uint32 = 0xff52
	KeyRight     uint32 = 0xff53
	KeyDown      uint32 = 0xff54
	KeyPageUp    uint32 = 0xff55
	KeyPageDown  uint32 = 0xff56
	KeyEnd       uint32 = 0xff57

	KeyF1  uint32 = 0xffbe
	KeyF2  uint32 = 0xffbf
	KeyF3  uint32 = 0xffc0
	KeyF4  uint32 = 0xffc1
	KeyF5  uint32 = 0xffc2
	KeyF6  uint32 = 0xffc3
	KeyF7  uint32 = 0xffc4
	KeyF8  uint32 = 0xffc5
	KeyF9  uint32 = 0xffc6
	KeyF10 uint32 = 0xffc7
	KeyF11 uint32 = 0xffc8
	KeyF12 uint32 = 0xffc9

	KeyShiftL   uint32 = 0xffe1
	KeyControlL uint32 = 0xffe3
	KeyCapsLock uint32 = 0xffe5
	KeyAltL     uint32 = 0xffe9
	KeySuperL   uint32 = 0xffeb
)

// unicodeKeysymBase là tiền tố keysym X11 cho ký tự Unicode ngoài Latin-1.
const unicodeKeysymBase uint32 = 0x01000000

// KeysymFromRune đổi rune sang keysym X11: Latin-1 (<=0xFF) trùng mã ký tự,
// ký tự còn lại dùng dạng 0x01000000+rune. Rune không hợp lệ trả 0.
func KeysymFromRune(r rune) uint32 {
	switch {
	case r < 0 || r > 0x10FFFF:
		return 0
	case r <= 0xFF:
		return uint32(r)
	default:
		return unicodeKeysymBase + uint32(r)
	}
}
