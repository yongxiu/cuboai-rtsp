package tutk

import (
	"encoding/binary"
	"fmt"
)

const FrameInfoLen = 24

// VideoCodec identifies the video elementary stream codec.
type VideoCodec string

const (
	CodecUnknown VideoCodec = ""
	CodecH264    VideoCodec = "h264"
	CodecHEVC    VideoCodec = "hevc"
)

// VideoFrameInfo represents the decoded 24-byte TUTK video FRAMEINFO trailer.
type VideoFrameInfo struct {
	CodecID     uint16
	Codec       VideoCodec
	IsKeyframe  bool
	Width       uint16
	Height      uint16
	TSSec       uint32
	TSMSField   uint32
	FrameNo     uint32
	TimestampMS int64
	TSValid     bool
}

// AudioFrameInfo represents the decoded 24-byte TUTK audio FRAMEINFO trailer.
type AudioFrameInfo struct {
	CodecID    uint16
	SampleRate uint16
	Channels   uint16
	TSSec      uint32
	TSValid    bool
}

// AccessUnit is one reassembled video or audio access unit emitted by a TUTK session.
type AccessUnit struct {
	IsAudio bool
	Data    []byte
	VideoFI *VideoFrameInfo
	AudioFI *AudioFrameInfo
}

var validAudioRates = map[uint16]bool{
	8000: true, 11025: true, 12000: true, 16000: true,
	22050: true, 24000: true, 32000: true, 44100: true, 48000: true,
}

// SilentAAC16kMonoADTS is an ffmpeg-verified 11-byte silent AAC-LC 16 kHz mono ADTS frame
// (7-byte ADTS header + 4-byte raw silent AAC block).
var SilentAAC16kMonoADTS = []byte{
	0xff, 0xf1, 0x60, 0x40, 0x01, 0x7f, 0xfc,
	0x01, 0x18, 0x20, 0x07,
}

func codecFromID(cid uint16) VideoCodec {
	switch cid {
	case 0x004e:
		return CodecH264
	case 0x0050:
		return CodecHEVC
	default:
		return CodecUnknown
	}
}

// LooksLikeVideoFrameInfo checks whether fi is a plausible 24-byte video FRAMEINFO trailer.
func LooksLikeVideoFrameInfo(fi []byte) bool {
	if len(fi) < FrameInfoLen {
		return false
	}
	cid := binary.LittleEndian.Uint16(fi[0:2])
	if cid < 0x004c || cid > 0x0050 {
		return false
	}
	w := binary.LittleEndian.Uint16(fi[8:10])
	h := binary.LittleEndian.Uint16(fi[10:12])
	return w >= 64 && w <= 8192 && h >= 64 && h <= 8192
}

// ParseVideoFrameInfo decodes a validated 24-byte TUTK video FRAMEINFO trailer.
func ParseVideoFrameInfo(fi []byte) *VideoFrameInfo {
	cid := binary.LittleEndian.Uint16(fi[0:2])
	sec := binary.LittleEndian.Uint32(fi[12:16])
	ms := binary.LittleEndian.Uint32(fi[16:20])
	fno := binary.LittleEndian.Uint32(fi[20:24])
	return &VideoFrameInfo{
		CodecID:     cid,
		Codec:       codecFromID(cid),
		IsKeyframe:  (fi[2] & 0x01) != 0,
		Width:       binary.LittleEndian.Uint16(fi[8:10]),
		Height:      binary.LittleEndian.Uint16(fi[10:12]),
		TSSec:       sec,
		TSMSField:   ms,
		FrameNo:     fno,
		TimestampMS: int64(sec)*1000 + int64(ms),
		TSValid:     ms <= 999,
	}
}

// LooksLikeAudioFrameInfo checks whether fi is a plausible 24-byte audio FRAMEINFO trailer.
func LooksLikeAudioFrameInfo(fi []byte) bool {
	if len(fi) < FrameInfoLen {
		return false
	}
	cid := binary.LittleEndian.Uint16(fi[0:2])
	if cid < 0x0086 || cid > 0x008d {
		return false
	}
	sr := binary.LittleEndian.Uint16(fi[8:10])
	ch := binary.LittleEndian.Uint16(fi[10:12])
	return validAudioRates[sr] && ch >= 1 && ch <= 2
}

// ParseAudioFrameInfo decodes a validated 24-byte TUTK audio FRAMEINFO trailer.
func ParseAudioFrameInfo(fi []byte) *AudioFrameInfo {
	return &AudioFrameInfo{
		CodecID:    binary.LittleEndian.Uint16(fi[0:2]),
		SampleRate: binary.LittleEndian.Uint16(fi[8:10]),
		Channels:   binary.LittleEndian.Uint16(fi[10:12]),
		TSSec:      binary.LittleEndian.Uint32(fi[12:16]),
		TSValid:    true,
	}
}

// ADTSFrameLen returns the declared ADTS frame length if b starts with a valid ADTS sync word.
func ADTSFrameLen(b []byte) (int, bool) {
	if len(b) < 7 || b[0] != 0xff || (b[1]&0xf6) != 0xf0 {
		return 0, false
	}
	fl := (int(b[3]&0x03) << 11) | (int(b[4]) << 3) | int((b[5]>>5)&0x07)
	return fl, fl >= 7
}

// StripADTS removes the 7-byte (or 9-byte if CRC present) ADTS header and returns the raw AAC AU.
func StripADTS(adts []byte) ([]byte, bool) {
	fl, ok := ADTSFrameLen(adts)
	if !ok || fl > len(adts) {
		return nil, false
	}
	hdrLen := 7
	if adts[1]&0x01 == 0 {
		hdrLen = 9
	}
	if fl <= hdrLen {
		return nil, false
	}
	return adts[hdrLen:fl], true
}

var adtsSampleRates = [...]int{
	96000, 88200, 64000, 48000, 44100, 32000,
	24000, 22050, 16000, 12000, 11025, 8000, 7350,
}

// WrapADTS prepends a 7-byte AAC-LC ADTS header to a raw AAC access unit.
func WrapADTS(rawAU []byte, sampleRate, channels int) ([]byte, error) {
	freqIdx := -1
	for i, sr := range adtsSampleRates {
		if sr == sampleRate {
			freqIdx = i
			break
		}
	}
	if freqIdx < 0 {
		return nil, fmt.Errorf("unsupported AAC sample rate: %d", sampleRate)
	}
	if channels < 1 || channels > 7 {
		return nil, fmt.Errorf("unsupported AAC channels: %d", channels)
	}
	frameLen := 7 + len(rawAU)
	if frameLen >= (1 << 13) {
		return nil, fmt.Errorf("AAC frame too large for ADTS: %d", frameLen)
	}
	out := make([]byte, frameLen)
	// profile = AAC-LC (objectType=2 -> ADTS profile=1)
	profile := 1
	out[0] = 0xff
	out[1] = 0xf1 // MPEG-4, Layer 0, no CRC
	out[2] = byte((profile << 6) | (freqIdx << 2) | ((channels >> 2) & 0x01))
	out[3] = byte(((channels & 0x03) << 6) | ((frameLen >> 11) & 0x03))
	out[4] = byte((frameLen >> 3) & 0xff)
	out[5] = byte(((frameLen & 0x07) << 5) | 0x1f)
	out[6] = 0xfc
	copy(out[7:], rawAU)
	return out, nil
}

// SplitAnnexB splits an Annex-B byte stream into individual NAL units (start codes stripped).
func SplitAnnexB(au []byte) [][]byte {
	var nalus [][]byte
	n := len(au)
	start := -1
	i := 0
	for i < n {
		scLen := 0
		if i+3 <= n && au[i] == 0 && au[i+1] == 0 {
			if au[i+2] == 1 {
				scLen = 3
			} else if i+4 <= n && au[i+2] == 0 && au[i+3] == 1 {
				scLen = 4
			}
		}
		if scLen > 0 {
			if start >= 0 && i > start {
				nalus = append(nalus, au[start:i])
			}
			i += scLen
			start = i
		} else {
			i++
		}
	}
	if start >= 0 && start < n {
		nalus = append(nalus, au[start:n])
	}
	return nalus
}

// hevcHdrOK verifies a valid single-layer HEVC 2-byte NAL header so H.264 P-slice
// 0x41 never aliases HEVC VPS (type 32).
func hevcHdrOK(b0, b1 byte) bool {
	return (b0&0x81) == 0 && (b1>>3) == 0 && (b1&0x07) != 0
}

// DetectVideoCodec sniffs H.264 vs HEVC from an Annex-B access unit.
// Returns CodecUnknown when the AU contains only ambiguous P-slices.
func DetectVideoCodec(au []byte) VideoCodec {
	nalus := SplitAnnexB(au)
	h264IDR := false
	hevcPic := false
	for _, nalu := range nalus {
		if len(nalu) == 0 || (nalu[0]&0x80) != 0 {
			continue
		}
		b0 := nalu[0]
		hv := len(nalu) >= 2 && hevcHdrOK(b0, nalu[1])
		if !hv {
			t := b0 & 0x1f
			if t == 7 || t == 8 { // H.264 SPS / PPS
				return CodecH264
			}
			if t == 5 { // H.264 IDR
				h264IDR = true
			}
		} else {
			t := (b0 >> 1) & 0x3f
			if t == 32 || t == 33 || t == 34 { // HEVC VPS / SPS / PPS
				return CodecHEVC
			}
			if t >= 19 && t <= 21 { // HEVC IDR / CRA
				hevcPic = true
			}
		}
	}
	if hevcPic {
		return CodecHEVC
	}
	if h264IDR {
		return CodecH264
	}
	return CodecUnknown
}

// IsVideoKeyframe checks if an Annex-B AU contains a keyframe for either H.264 or HEVC.
func IsVideoKeyframe(au []byte, codec VideoCodec) bool {
	for _, nalu := range SplitAnnexB(au) {
		if len(nalu) == 0 || (nalu[0]&0x80) != 0 {
			continue
		}
		b0 := nalu[0]
		hv := len(nalu) >= 2 && hevcHdrOK(b0, nalu[1])
		switch codec {
		case CodecHEVC:
			if hv {
				t := (b0 >> 1) & 0x3f
				if t == 32 || t == 33 || t == 34 || (t >= 19 && t <= 21) {
					return true
				}
			}
		case CodecH264:
			if !hv {
				t := b0 & 0x1f
				if t == 7 || t == 8 || t == 5 {
					return true
				}
			}
		default:
			if hv {
				t := (b0 >> 1) & 0x3f
				if t == 32 || t == 33 || t == 34 || (t >= 19 && t <= 21) {
					return true
				}
			} else {
				t := b0 & 0x1f
				if t == 7 || t == 8 || t == 5 {
					return true
				}
			}
		}
	}
	return false
}

// ExtractH264Params extracts SPS and PPS NAL units (without start codes) if present.
func ExtractH264Params(nalus [][]byte) (sps, pps []byte) {
	for _, nalu := range nalus {
		if len(nalu) == 0 {
			continue
		}
		switch nalu[0] & 0x1f {
		case 7:
			sps = append([]byte(nil), nalu...)
		case 8:
			pps = append([]byte(nil), nalu...)
		}
	}
	return sps, pps
}

// ExtractH265Params extracts VPS, SPS, and PPS NAL units (without start codes) if present.
func ExtractH265Params(nalus [][]byte) (vps, sps, pps []byte) {
	for _, nalu := range nalus {
		if len(nalu) < 2 {
			continue
		}
		switch (nalu[0] >> 1) & 0x3f {
		case 32:
			vps = append([]byte(nil), nalu...)
		case 33:
			sps = append([]byte(nil), nalu...)
		case 34:
			pps = append([]byte(nil), nalu...)
		}
	}
	return vps, sps, pps
}
