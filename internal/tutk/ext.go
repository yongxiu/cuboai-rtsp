package tutk

import "encoding/binary"

// StripAVExt normalizes a camera DATA frame (sub-type 0x0C) carrying the 8-byte
// header extension (bit 0x08 in dec[29]).
// When stripped, it returns (normalized, camClock, true); otherwise (dec, 0, false).
func StripAVExt(dec []byte) ([]byte, uint16, bool) {
	if len(dec) >= 76 && dec[28] == 0x0c && (dec[29]&0x08) != 0 {
		avlen := int(binary.LittleEndian.Uint16(dec[60:62]))
		if avlen == len(dec)-72 {
			camClock := binary.LittleEndian.Uint16(dec[36:38])
			out := make([]byte, len(dec)-8)
			copy(out[:36], dec[:36])
			copy(out[36:], dec[44:])
			out[29] &^= 0x08
			return out, camClock, true
		}
	}
	return dec, 0, false
}
