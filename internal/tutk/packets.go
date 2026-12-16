package tutk

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"time"
)

var (
	lsHead16   = [16]byte{0x04, 0x02, 0x1a, 0x02, 0x48, 0x00, 0x00, 0x00, 0x01, 0x06, 0x21, 0x00, 0x00, 0x00, 0x00, 0x00}
	lsMid8     = [8]byte{0x00, 0x00, 0x00, 0x00, 0x01, 0x01, 0x02, 0x04}
	lsTrailer8 = [8]byte{0x63, 0x04, 0x13, 0x13, 0x04, 0x0c, 0x0c, 0x63}

	avHead12 = [12]byte{0x04, 0x02, 0x1a, 0x0a, 0x46, 0x02, 0x00, 0x00, 0x07, 0x04, 0x21, 0x00}

	keepaliveDec = [24]byte{
		0x01, 0x42, 0x10, 0x60, 0x00, 0x01, 0x00, 0x00,
		0x00, 0x40, 0xa0, 0x21, 0x80, 0x0a, 0x00, 0x00,
		0x5f, 0xe2, 0x43, 0xc9, 0xfe, 0xce, 0x1d, 0xc4,
	}
	keepaliveProbeSig = [8]byte{0x10, 0x40, 0xc0, 0x21, 0x80, 0x0a, 0x00, 0x00}

	talkGrantCapDefault = [4]byte{0xe0, 0xfe, 0xfe, 0x01}
)

// GenR generates a fresh per-session 16-bit random ID in [1, 0xFFFE].
func GenR() uint16 {
	var b [2]byte
	_, _ = rand.Read(b[:])
	v := binary.LittleEndian.Uint16(b[:])
	return (v % 0xFFFE) + 1
}

func buildLSPlaintext(uid string, r uint16, mid [6]byte, ack bool) ([]byte, error) {
	if len(uid) > 20 {
		return nil, fmt.Errorf("UID longer than 20 bytes: %d", len(uid))
	}
	p := make([]byte, 88)
	copy(p[0:16], lsHead16[:])
	copy(p[16:16+len(uid)], uid)
	copy(p[48:56], lsMid8[:])
	binary.LittleEndian.PutUint16(p[56:58], r)
	copy(p[58:64], mid[:])
	if ack {
		p[64] = 0x02
	} else {
		p[64] = 0x01
	}
	copy(p[80:88], lsTrailer8[:])
	return p, nil
}

// BuildProbe builds the 88-byte LAN-search probe packet (no tail swap).
func BuildProbe(uid string, r uint16, mid [6]byte) ([]byte, error) {
	p, err := buildLSPlaintext(uid, r, mid, false)
	if err != nil {
		return nil, err
	}
	return Transcode(p, false), nil
}

// BuildAck builds the 88-byte LAN-search ACK packet (no tail swap).
func BuildAck(uid string, r uint16, mid [6]byte) ([]byte, error) {
	p, err := buildLSPlaintext(uid, r, mid, true)
	if err != nil {
		return nil, err
	}
	return Transcode(p, false), nil
}

// RecoverRFromNO extracts the camera's echoed session R from plaintext[188:190] of nO.
func RecoverRFromNO(nORaw []byte) (uint16, bool) {
	if len(nORaw) < 190 {
		return 0, false
	}
	dec := InvTranscode(nORaw)
	return binary.LittleEndian.Uint16(dec[188:190]), true
}

// BuildAVConnect builds a 598-byte AV-connect wire packet for the given channel.
func BuildAVConnect(r uint16, channel uint8, account, password string, token uint32, mid [6]byte, iotcChannel uint8) []byte {
	p := make([]byte, 598)
	copy(p[0:12], avHead12[:])
	p[6] = channel
	binary.LittleEndian.PutUint16(p[12:14], r)
	p[14] = iotcChannel
	p[16] = 0x0c
	binary.LittleEndian.PutUint16(p[20:22], r)
	copy(p[22:28], mid[:])
	if channel%2 == 0 {
		p[29] = 0x00
		p[46] = 0x01
	} else {
		p[29] = 0x20
		p[46] = 0x00
	}
	p[30] = 0x0b
	p[44] = 0x22
	p[45] = 0x02
	binary.LittleEndian.PutUint32(p[48:52], token+uint32(channel%2))
	copy(p[52:309], account)
	copy(p[309:566], password)
	p[566] = 0x01
	p[570] = 0x04
	p[574] = 0xfb
	p[575] = 0x07
	p[576] = 0x1f
	p[588] = 0x03
	p[594] = 0x01
	p[3] |= 0x02
	return Transcode(p, true)
}

// BuildInitKeepalive builds the initial 24-byte keepalive sent right after grant.
func BuildInitKeepalive() []byte {
	return XORFrame(keepaliveDec[:])
}

// IsKeepaliveProbe checks whether raw is a 24-byte camera liveness probe.
func IsKeepaliveProbe(raw []byte) bool {
	if len(raw) != 24 {
		return false
	}
	dec := XORFrame(raw)
	return bytes.Equal(dec[8:16], keepaliveProbeSig[:])
}

// BuildKeepaliveReply builds the 24-byte keepalive reply echoing [16:24] from the probe.
func BuildKeepaliveReply(probeRaw []byte) ([]byte, [4]byte) {
	pd := XORFrame(probeRaw)
	var fp [4]byte
	copy(fp[:], pd[16:20])
	plain := make([]byte, 24)
	copy(plain[0:16], keepaliveDec[0:16])
	plain[0] = 0x02
	copy(plain[16:24], pd[16:24])
	return XORFrame(plain), fp
}

// BuildClose builds the 24-byte IOTC session-close control frame (sent 3x on disconnect).
func BuildClose(r uint16, sessionFP *[4]byte) []byte {
	plain := make([]byte, 24)
	copy(plain[0:20], keepaliveDec[0:20])
	if sessionFP != nil {
		copy(plain[16:20], sessionFP[:])
	}
	plain[20] = byte((r>>8)&0xFF) ^ 0x28
	plain[21] = 0xce
	plain[22] = 0x1d
	plain[23] = byte(r&0xFF) ^ 0x89
	return XORFrame(plain)
}

// BuildIOCTLData builds an AV/IOCTL DATA request frame (sub-type 0x0C).
func BuildIOCTLData(r, seq, relseq, frmno uint16, ioType uint32, payload []byte, mid [6]byte) []byte {
	total := 68 + len(payload)
	p := make([]byte, total)
	p[0], p[1], p[2], p[3] = 0x04, 0x02, 0x1a, 0x0a
	binary.LittleEndian.PutUint16(p[4:6], uint16(total-16))
	binary.LittleEndian.PutUint16(p[6:8], seq)
	p[8], p[9], p[10], p[11] = 0x07, 0x04, 0x21, 0x00
	binary.LittleEndian.PutUint16(p[12:14], r)
	p[16] = 0x0c
	binary.LittleEndian.PutUint16(p[20:22], r)
	copy(p[22:28], mid[:])
	p[28] = 0x0c
	p[30] = 0x0b
	binary.LittleEndian.PutUint16(p[32:34], relseq)
	p[45] = 0x70
	binary.LittleEndian.PutUint16(p[46:48], frmno)
	p[48] = 0x01
	binary.LittleEndian.PutUint16(p[52:54], uint16(4+len(payload)))
	binary.LittleEndian.PutUint16(p[56:58], frmno)
	binary.LittleEndian.PutUint32(p[64:68], ioType)
	copy(p[68:], payload)
	return Transcode(p, true)
}

// BuildDataAck builds an IOTC data-channel ACK/SACK frame (sub-type 0x09).
// sack contains absolute camera fragment-seqs (missing holes in selective-repeat mode);
// each entry is encoded on the wire as (frag - C) & 0xFFFF.
func BuildDataAck(r, seq, relseq, ackord, C, D, dataAck uint16, sack []uint16, ts32 *uint32, mid [6]byte) []byte {
	n := len(sack)
	slots := n
	if slots < 1 {
		slots = 1
	}
	frameLen := 50 + 2*slots
	p := make([]byte, frameLen)
	p[0], p[1], p[2], p[3] = 0x04, 0x02, 0x1a, 0x0a
	binary.LittleEndian.PutUint16(p[4:6], uint16(frameLen-16))
	binary.LittleEndian.PutUint16(p[6:8], seq)
	p[8], p[9], p[10], p[11] = 0x07, 0x04, 0x21, 0x00
	binary.LittleEndian.PutUint16(p[12:14], r)
	p[16] = 0x0c
	binary.LittleEndian.PutUint16(p[20:22], r)
	copy(p[22:28], mid[:])
	p[28] = 0x09
	p[30] = 0x0b
	binary.LittleEndian.PutUint16(p[32:34], relseq)
	binary.LittleEndian.PutUint16(p[36:38], C)
	binary.LittleEndian.PutUint16(p[38:40], D)
	binary.LittleEndian.PutUint16(p[40:42], dataAck)
	binary.LittleEndian.PutUint16(p[42:44], uint16(n))
	binary.LittleEndian.PutUint16(p[46:48], ackord)

	ms16 := uint16(time.Now().UnixMilli() & 0xFFFF)
	if n == 0 {
		if ts32 != nil {
			v := *ts32
			binary.LittleEndian.PutUint16(p[48:50], uint16((v>>16)&0xFFFF))
			binary.LittleEndian.PutUint16(p[50:52], uint16(v&0xFFFF))
		} else {
			binary.LittleEndian.PutUint16(p[48:50], 0x1a22)
			binary.LittleEndian.PutUint16(p[50:52], ms16)
		}
	} else {
		binary.LittleEndian.PutUint16(p[48:50], ms16)
		for i, frag := range sack {
			binary.LittleEndian.PutUint16(p[50+2*i:52+2*i], frag-C)
		}
	}
	return Transcode(p, true)
}

// BuildResendReq builds the 44-byte AVStatistic / NAK frame (sub-type 0x0A).
func BuildResendReq(r, seq, relseq uint16, highwater uint32, resendTimeoutMS uint16, mid [6]byte) []byte {
	p := make([]byte, 44)
	p[0], p[1], p[2], p[3] = 0x04, 0x02, 0x1a, 0x0a
	binary.LittleEndian.PutUint16(p[4:6], 28)
	binary.LittleEndian.PutUint16(p[6:8], seq)
	p[8], p[9], p[10], p[11] = 0x07, 0x04, 0x21, 0x00
	binary.LittleEndian.PutUint16(p[12:14], r)
	p[16] = 0x0c
	binary.LittleEndian.PutUint16(p[20:22], r)
	copy(p[22:28], mid[:])
	p[28] = 0x0a
	p[29] = 0x08
	p[30] = 0x0b
	binary.LittleEndian.PutUint16(p[32:34], relseq)
	ms := uint16(time.Now().UnixMilli() & 0xFFFF)
	binary.LittleEndian.PutUint16(p[36:38], ms)
	binary.LittleEndian.PutUint16(p[38:40], resendTimeoutMS)
	binary.LittleEndian.PutUint32(p[40:44], highwater)
	return Transcode(p, true)
}

// BuildResendB builds the 48-byte AVStatisticACK companion frame (sub-type 0x0B).
// ts must echo the camera's ms clock (captured from cam->host 0x0A or AV ext) to arm retransmission.
func BuildResendB(r, seq, recvCount, ts uint16, mid [6]byte) []byte {
	p := make([]byte, 48)
	p[0], p[1], p[2], p[3] = 0x04, 0x02, 0x1a, 0x0a
	binary.LittleEndian.PutUint16(p[4:6], 32)
	binary.LittleEndian.PutUint16(p[6:8], seq)
	p[8], p[9], p[10], p[11] = 0x07, 0x04, 0x21, 0x00
	binary.LittleEndian.PutUint16(p[12:14], r)
	p[16] = 0x0c
	binary.LittleEndian.PutUint16(p[20:22], r)
	copy(p[22:28], mid[:])
	p[28] = 0x0b
	p[30] = 0x0b
	binary.LittleEndian.PutUint16(p[36:38], ts)
	binary.LittleEndian.PutUint16(p[38:40], recvCount)
	binary.LittleEndian.PutUint16(p[40:42], recvCount)
	return Transcode(p, true)
}

// BuildTalkFrameInfo builds the 24-byte audio FRAMEINFO trailer appended to talkback ADTS frames.
func BuildTalkFrameInfo(tsSec uint32, rate uint16) [24]byte {
	var b [24]byte
	binary.LittleEndian.PutUint16(b[0:2], 0x0088)
	binary.LittleEndian.PutUint16(b[8:10], rate)
	binary.LittleEndian.PutUint16(b[10:12], 1)
	binary.LittleEndian.PutUint32(b[12:16], tsSec)
	return b
}

// BuildTalkGrant builds the 88-byte talk-channel GRANT (host->cam) replying to camera talk-login.
func BuildTalkGrant(r uint16, channel uint8, seq uint16, loginDec []byte, capWord *[4]byte, mid [6]byte) []byte {
	p := make([]byte, 88)
	p[0], p[1], p[2], p[3] = 0x04, 0x02, 0x1a, 0x0a
	binary.LittleEndian.PutUint16(p[4:6], 88-16)
	binary.LittleEndian.PutUint16(p[6:8], seq)
	p[8], p[9], p[10], p[11] = 0x07, 0x04, 0x21, 0x00
	binary.LittleEndian.PutUint16(p[12:14], r)
	p[14] = channel
	p[16] = 0x0c
	binary.LittleEndian.PutUint16(p[20:22], r)
	copy(p[22:28], mid[:])
	p[28] = 0x00
	p[29] = 0x21
	p[30] = 0x0b
	if capWord != nil {
		copy(p[32:36], capWord[:])
	} else {
		copy(p[32:36], talkGrantCapDefault[:])
	}
	binary.LittleEndian.PutUint32(p[44:48], 0x24)
	if len(loginDec) >= 52 {
		copy(p[48:52], loginDec[48:52])
	} else {
		_, _ = rand.Read(p[48:52])
	}
	copy(p[56:60], []byte{0x00, 0x01, 0x00, 0x01})
	copy(p[60:64], []byte{0x01, 0x00, 0x00, 0x00})
	copy(p[64:68], []byte{0x04, 0x00, 0x00, 0x00})
	copy(p[68:72], []byte{0xfb, 0x07, 0x1f, 0x00})
	copy(p[80:84], []byte{0x63, 0x06, 0x13, 0x10})
	copy(p[84:88], []byte{0x04, 0x0c, 0x0c, 0x63})
	return Transcode(p, true)
}

// BuildTalkAudio builds a talk-channel AV-DATA frame carrying ADTS + 24-byte FRAMEINFO trailer.
func BuildTalkAudio(r uint16, channel uint8, seq, relseq, frag, msgidx uint16, au []byte, mid [6]byte) []byte {
	total := 64 + len(au)
	p := make([]byte, total)
	p[0], p[1], p[2], p[3] = 0x04, 0x02, 0x1a, 0x0a
	binary.LittleEndian.PutUint16(p[4:6], uint16(total-16))
	binary.LittleEndian.PutUint16(p[6:8], seq)
	p[8], p[9], p[10], p[11] = 0x07, 0x04, 0x21, 0x00
	binary.LittleEndian.PutUint16(p[12:14], r)
	p[14] = channel
	p[16] = 0x0c
	binary.LittleEndian.PutUint16(p[20:22], r)
	copy(p[22:28], mid[:])
	p[28] = 0x0c
	p[29] = 0x01
	p[30] = 0x0b
	binary.LittleEndian.PutUint16(p[32:34], relseq)
	p[34] = 0x0b
	p[39] = 0x14
	p[40] = 0x01
	p[44] = 0x03
	p[45] = 0x01
	binary.LittleEndian.PutUint16(p[46:48], frag)
	p[48] = 0x01
	p[50] = 0x18
	binary.LittleEndian.PutUint16(p[52:54], uint16(len(au)))
	binary.LittleEndian.PutUint16(p[56:58], msgidx)
	binary.LittleEndian.PutUint32(p[60:64], uint32(msgidx)+1)
	copy(p[64:], au)
	return Transcode(p, true)
}

// UnwrapIndex lifts a u16 wire counter forward into doneUpto's unbounded monotonic space.
func UnwrapIndex(idxU16 uint16, doneUpto int64) int64 {
	return doneUpto + int64(uint16(int64(idxU16)-doneUpto))
}

// UnwrapIndexBack lifts a u16 wire counter backward into cur's unbounded monotonic space.
func UnwrapIndexBack(idxU16 uint16, cur int64) int64 {
	return cur - int64(uint16(cur-int64(idxU16)))
}
