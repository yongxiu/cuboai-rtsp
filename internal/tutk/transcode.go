package tutk

import (
	"crypto/rand"
	"encoding/binary"
	"math/bits"
	"net"
	"sync"
)

// Fixed TUTK TransCodePartial constants.
var (
	// xorKey equals TransCodePartial(16 zero bytes).
	xorKey = [16]byte{
		0x6e, 0x2e, 0x8d, 0x8c, 0x40, 0xd0, 0x40, 0xca,
		0x2d, 0x6d, 0x28, 0x0c, 0x40, 0xe4, 0xca, 0xd8,
	}
	// transKey is the first 16 bytes of "Charlie is the designer of P2P!!".
	transKey = [16]byte{
		'C', 'h', 'a', 'r', 'l', 'i', 'e', ' ',
		'i', 's', ' ', 't', 'h', 'e', ' ', 'd',
	}
	k0  = binary.LittleEndian.Uint32(transKey[0:4])
	k4  = binary.LittleEndian.Uint32(transKey[4:8])
	k8  = binary.LittleEndian.Uint32(transKey[8:12])
	k12 = binary.LittleEndian.Uint32(transKey[12:16])

	avMIDOnce sync.Once
	avMIDVal  [6]byte
)

// ComputeAVMID returns the 6-byte client fingerprint derived from the first
// non-loopback network interface MAC using TUTK's fixed byte permutation:
// [mac[1], mac[0], mac[5], mac[4], mac[3], mac[2]].
// Falls back to 6 random bytes if no NIC MAC is available.
func ComputeAVMID() [6]byte {
	avMIDOnce.Do(func() {
		ifaces, err := net.Interfaces()
		if err == nil {
			for _, iface := range ifaces {
				if iface.Flags&net.FlagLoopback != 0 {
					continue
				}
				mac := iface.HardwareAddr
				if len(mac) < 6 {
					continue
				}
				allZero := true
				for i := 0; i < 6; i++ {
					if mac[i] != 0 {
						allZero = false
						break
					}
				}
				if allZero {
					continue
				}
				avMIDVal = [6]byte{mac[1], mac[0], mac[5], mac[4], mac[3], mac[2]}
				return
			}
		}
		_, _ = rand.Read(avMIDVal[:])
	})
	return avMIDVal
}

// XORFrame XORs data with the repeating 16-byte frame key (TransCodePartial of zeros).
func XORFrame(data []byte) []byte {
	out := make([]byte, len(data))
	for i, b := range data {
		out[i] = b ^ xorKey[i&15]
	}
	return out
}

func blockTransform(dst, src []byte) {
	w0 := binary.LittleEndian.Uint32(src[0:4])
	w1 := binary.LittleEndian.Uint32(src[4:8])
	w2 := binary.LittleEndian.Uint32(src[8:12])
	w3 := binary.LittleEndian.Uint32(src[12:16])

	A := bits.RotateLeft32(w0, -1) ^ k0
	B := bits.RotateLeft32(w1, -5) ^ k4
	C := bits.RotateLeft32(w2, -9) ^ k8
	D := bits.RotateLeft32(w3, -13) ^ k12

	a0, a1, a2, a3 := A&0xFF, (A>>8)&0xFF, (A>>16)&0xFF, (A>>24)&0xFF
	b0, b1, b2, b3 := B&0xFF, (B>>8)&0xFF, (B>>16)&0xFF, (B>>24)&0xFF
	c0, c1, c2, c3 := C&0xFF, (C>>8)&0xFF, (C>>16)&0xFF, (C>>24)&0xFF
	d0, d1, d2, d3 := D&0xFF, (D>>8)&0xFF, (D>>16)&0xFF, (D>>24)&0xFF

	ecx := (d2 << 24) | (d0 << 16) | (c2 << 8) | d1
	r10 := (a0 << 24) | (b1 << 16) | (a1 << 8) | a2
	r8 := (d3 << 24) | (c0 << 16) | (c1 << 8) | c3
	r9 := (a3 << 24) | (b3 << 16) | (b0 << 8) | b2

	binary.LittleEndian.PutUint32(dst[0:4], bits.RotateLeft32(r8, -3))
	binary.LittleEndian.PutUint32(dst[4:8], bits.RotateLeft32(ecx, -7))
	binary.LittleEndian.PutUint32(dst[8:12], bits.RotateLeft32(r10, -11))
	binary.LittleEndian.PutUint32(dst[12:16], bits.RotateLeft32(r9, -15))
}

func invBlockTransform(dst, src []byte) {
	o0 := binary.LittleEndian.Uint32(src[0:4])
	o1 := binary.LittleEndian.Uint32(src[4:8])
	o2 := binary.LittleEndian.Uint32(src[8:12])
	o3 := binary.LittleEndian.Uint32(src[12:16])

	r8 := bits.RotateLeft32(o0, 3)
	ecx := bits.RotateLeft32(o1, 7)
	r10 := bits.RotateLeft32(o2, 11)
	r9 := bits.RotateLeft32(o3, 15)

	d2, d0, c2, d1 := (ecx>>24)&0xFF, (ecx>>16)&0xFF, (ecx>>8)&0xFF, ecx&0xFF
	a0, b1, a1, a2 := (r10>>24)&0xFF, (r10>>16)&0xFF, (r10>>8)&0xFF, r10&0xFF
	d3, c0, c1, c3 := (r8>>24)&0xFF, (r8>>16)&0xFF, (r8>>8)&0xFF, r8&0xFF
	a3, b3, b0, b2 := (r9>>24)&0xFF, (r9>>16)&0xFF, (r9>>8)&0xFF, r9&0xFF

	A := a0 | (a1 << 8) | (a2 << 16) | (a3 << 24)
	B := b0 | (b1 << 8) | (b2 << 16) | (b3 << 24)
	C := c0 | (c1 << 8) | (c2 << 16) | (c3 << 24)
	D := d0 | (d1 << 8) | (d2 << 16) | (d3 << 24)

	binary.LittleEndian.PutUint32(dst[0:4], bits.RotateLeft32(A^k0, 1))
	binary.LittleEndian.PutUint32(dst[4:8], bits.RotateLeft32(B^k4, 5))
	binary.LittleEndian.PutUint32(dst[8:12], bits.RotateLeft32(C^k8, 9))
	binary.LittleEndian.PutUint32(dst[12:16], bits.RotateLeft32(D^k12, 13))
}

// tailSwap applies the TUTK TransCodePartial tail Swap involution for lengths 2, 4, and 8.
func tailSwap(dst, src []byte) {
	switch len(src) {
	case 2:
		dst[0], dst[1] = src[1], src[0]
	case 4:
		dst[0], dst[1], dst[2], dst[3] = src[2], src[3], src[0], src[1]
	case 8:
		dst[0], dst[1], dst[2], dst[3], dst[4], dst[5], dst[6], dst[7] =
			src[7], src[4], src[3], src[2], src[1], src[6], src[5], src[0]
	default:
		copy(dst, src)
	}
}

// Transcode implements TUTK TransCodePartial (plaintext -> wire).
// Pass swapTail=true for post-connect data-channel frames (IOCTL/AV/ACK/NAK/talk)
// and swapTail=false for pre-session search frames (probe/search-ACK).
func Transcode(plain []byte, swapTail bool) []byte {
	n := len(plain)
	full := n &^ 15
	out := make([]byte, n)
	for off := 0; off < full; off += 16 {
		blockTransform(out[off:off+16], plain[off:off+16])
	}
	tl := n - full
	if tl > 0 {
		var tmp [16]byte
		for i := 0; i < tl; i++ {
			tmp[i] = transKey[i] ^ plain[full+i]
		}
		if swapTail {
			tailSwap(out[full:], tmp[:tl])
		} else {
			copy(out[full:], tmp[:tl])
		}
	}
	return out
}

// InvTranscode implements TUTK ReverseTransCodePartial (wire -> plaintext).
func InvTranscode(wire []byte) []byte {
	n := len(wire)
	full := n &^ 15
	out := make([]byte, n)
	for off := 0; off < full; off += 16 {
		invBlockTransform(out[off:off+16], wire[off:off+16])
	}
	tl := n - full
	if tl > 0 {
		var tmp [16]byte
		tailSwap(tmp[:tl], wire[full:])
		for i := 0; i < tl; i++ {
			out[full+i] = transKey[i] ^ tmp[i]
		}
	}
	return out
}
