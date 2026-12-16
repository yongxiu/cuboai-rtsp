package tutk

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

func TestTranscodeGoldenVectors(t *testing.T) {
	cases := []struct {
		n      int
		swap   string
		noSwap string
	}{
		{16, "8d8958c2e5efd34afea648295098c5b3", "8d8958c2e5efd34afea648295098c5b3"},
		{18, "8d8958c2e5efd34afea648295098c5b3ea1e", "8d8958c2e5efd34afea648295098c5b31eea"},
		{20, "8d8958c2e5efd34afea648295098c5b3c6be1eea", "8d8958c2e5efd34afea648295098c5b31eeac6be"},
		{22, "8d8958c2e5efd34afea648295098c5b31eeac6be9d7f", "8d8958c2e5efd34afea648295098c5b31eeac6be9d7f"},
		{24, "8d8958c2e5efd34afea648295098c5b3409dbec6ea5e7f1e", "8d8958c2e5efd34afea648295098c5b31eeac6be9d7f5e40"},
		{28, "8d8958c2e5efd34afea648295098c5b31eeac6be9d7f5e40ecd9ef80", "8d8958c2e5efd34afea648295098c5b31eeac6be9d7f5e40ecd9ef80"},
	}

	for _, tc := range cases {
		plain := make([]byte, tc.n)
		for i := range plain {
			plain[i] = byte((i*37 + 13) & 0xFF)
		}
		gotSwap := Transcode(plain, true)
		if !bytes.Equal(gotSwap, mustHex(t, tc.swap)) {
			t.Fatalf("n=%d swap mismatch:\n got: %x\nwant: %s", tc.n, gotSwap, tc.swap)
		}
		gotNoSwap := Transcode(plain, false)
		if !bytes.Equal(gotNoSwap, mustHex(t, tc.noSwap)) {
			t.Fatalf("n=%d noswap mismatch:\n got: %x\nwant: %s", tc.n, gotNoSwap, tc.noSwap)
		}
		roundtrip := InvTranscode(gotSwap)
		if !bytes.Equal(roundtrip, plain) {
			t.Fatalf("n=%d inv_transcode roundtrip failed", tc.n)
		}
	}
}

func TestWirePacketsMatchPythonReference(t *testing.T) {
	mid := [6]byte{0x23, 0x01, 0xab, 0x89, 0x67, 0x45}
	uid := "TESTUID1234567890123"
	const R uint16 = 0x42A7

	probe, err := BuildProbe(uid, R, mid)
	if err != nil {
		t.Fatal(err)
	}
	wantProbe := mustHex(t, "6e4c9d8c40d140ca2d2d882dc0e6cadc3d1daebb7552235979291d4912b1de4d6e2e8d8c40d040ca2e6d1b1f40d6cad8441c39e540a9f49c2d6f280c50e48ac86e2e8d8c40d040ca2d6d280c40e4cbd8206c726168656943")
	if !bytes.Equal(probe, wantProbe) {
		t.Fatalf("BuildProbe mismatch:\n got: %x\nwant: %x", probe, wantProbe)
	}

	ack, err := BuildAck(uid, R, mid)
	if err != nil {
		t.Fatal(err)
	}
	wantAck := mustHex(t, "6e4c9d8c40d140ca2d2d882dc0e6cadc3d1daebb7552235979291d4912b1de4d6e2e8d8c40d040ca2e6d1b1f40d6cad8441c39e540a9f49c2d6f280c50e48ac86e2e8d8c40d040ca2d4d280c40e4cad8206c726168656943")
	if !bytes.Equal(ack, wantAck) {
		t.Fatalf("BuildAck mismatch:\n got: %x\nwant: %x", ack, wantAck)
	}

	av0 := BuildAVConnect(R, 0, "admin@test", "secretpw", 0x12345678, mid, 0)
	wantAV0 := mustHex(t, "6e6c3dee40d530ca2d2d882d20eecafc14b8952c046140ca6dae280c30e4d8f26e2ead8e40c060ca2d6d280c40e4cad82839e97824d670cb48e06f6f56f65c9e6e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad83969ebac30d030cb4d68280c47e4fce86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad82e2e8d8c406041b42d6c280c40e4cad86e2e8d8c40d070ca2d8d290c40e4cbd8436860726c69")
	if !bytes.Equal(av0, wantAV0) {
		t.Fatalf("BuildAVConnect ch0 mismatch")
	}

	av1 := BuildAVConnect(R, 1, "admin@test", "secretpw", 0x12345678, mid, 0)
	wantAV1 := mustHex(t, "6e6c3dee40d530ca2d2c882d20eecafc14b8952c046340ca6dae280c30e4d8f26e2ead8e40d060ca2d6d280c40e4cad82839e97824d670cb48e06f6f56f65d9e6e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad83969ebac30d030cb4d68280c47e4fce86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c40e4cad82e2e8d8c406041b42d6c280c40e4cad86e2e8d8c40d070ca2d8d290c40e4cbd8436860726c69")
	if !bytes.Equal(av1, wantAV1) {
		t.Fatalf("BuildAVConnect ch1 mismatch")
	}

	ioctl := BuildIOCTLData(R, 40, 0, 0, 0x0300, []byte{0, 0, 0, 0, 4, 0, 1, 0}, mid)
	wantIOCTL := mustHex(t, "6e6c3dee40d530ca2d25882d80efc8da14b8952c046180ca6dae280c30e4d8f26e2e8d9c40d640ca2d6d280c40e4cad86e2e8d8c40d040ca2d6d280c80e4cbd8436b61726c6965206d732174")
	if !bytes.Equal(ioctl, wantIOCTL) {
		t.Fatalf("BuildIOCTLData mismatch:\n got: %x\nwant: %x", ioctl, wantIOCTL)
	}

	ts32 := uint32(0x1a221234)
	dataAckNoSack := BuildDataAck(R, 45, 3, 2, 100, 120, 5, nil, &ts32, mid)
	wantNoSack := mustHex(t, "6e6c3dee40d530ca2d20882d00eec8da14b8952c0461d0ca6dae280c30e4d8f26e2e8dcc40f140ca2d55280c00e4cdde55606172")
	if !bytes.Equal(dataAckNoSack, wantNoSack) {
		t.Fatalf("BuildDataAck(no sack) mismatch:\n got: %x\nwant: %x", dataAckNoSack, wantNoSack)
	}

	resendB := BuildResendB(R, 47, 8, 0x3344, mid)
	wantResendB := mustHex(t, "6e6c3dee40d530ca2d22882d40eec8da14b8952c0461f0ca6dae280c30e4d8f26e2e8d0c40d040ca0d65280c01e4caec")
	if !bytes.Equal(resendB, wantResendB) {
		t.Fatalf("BuildResendB mismatch:\n got: %x\nwant: %x", resendB, wantResendB)
	}

	fp := [4]byte{0x11, 0x22, 0x33, 0x44}
	closePkt := BuildClose(R, &fp)
	wantClose := mustHex(t, "6f6c9dec40d140ca2d2d882dc0eecad87f0cbec82a1e5de4")
	if !bytes.Equal(closePkt, wantClose) {
		t.Fatalf("BuildClose mismatch:\n got: %x\nwant: %x", closePkt, wantClose)
	}

	loginDec := make([]byte, 300)
	copy(loginDec[48:52], []byte{0xaa, 0xbb, 0xcc, 0xdd})
	capW := [4]byte{0xe0, 0xfe, 0xfe, 0x01}
	talkGrant := BuildTalkGrant(R, 1, 50, loginDec, &capW, mid)
	wantTalkGrant := mustHex(t, "6e6c3dee40c530ca2d3f882dc0eec8dc14b8952d046340ca6dae280c30e4d8f26e2ead8c40d000ca226dc6f340e4cad87e3e8d8c40d050ca26cdf2b04038cad86e2e8d8c40d040ca2d32280cf0e5caa6436862726e696520")
	if !bytes.Equal(talkGrant, wantTalkGrant) {
		t.Fatalf("BuildTalkGrant mismatch:\n got: %x\nwant: %x", talkGrant, wantTalkGrant)
	}

	fi := BuildTalkFrameInfo(1780000000, 16000)
	au := append(append([]byte(nil), SilentAAC16kMonoADTS...), fi[:]...)
	talkAudio := BuildTalkAudio(R, 1, 51, 7, 12, 12, au, mid)
	wantTalkAudio := mustHex(t, "6e6c3dee40c530ca2d3e882d70efc8dc14b8952d046180ca6dae280c30e4d8f26e2e8d8d401170ca3d0d880c40e48bd96e2e8d4c40d090ca2d6da80d70e4cbda0f2e9f0cc8d040ca4291370a51a4d528c4a88ccc40d140ca2d6d280ca065caca436861")
	if !bytes.Equal(talkAudio, wantTalkAudio) {
		t.Fatalf("BuildTalkAudio mismatch:\n got: %x\nwant: %x", talkAudio, wantTalkAudio)
	}
}

func TestFECRecoveryLeaveOneOut(t *testing.T) {
	const groupSize = 20
	co, _ := getFECCoefficients(groupSize)

	// Build 20 synthetic member blocks (bytes [44:] padded to 1044) and compute parity.
	allMembers := make([][]byte, groupSize)
	parity := make([]byte, fecBlockSize)
	for pos := 0; pos < groupSize; pos++ {
		blk := make([]byte, fecBlockSize)
		// Sub-header: frag-seq at [2:4], avlen at [8:10], non-zero AV id at [14:20].
		binary.LittleEndian.PutUint16(blk[2:4], uint16(1000+pos))
		binary.LittleEndian.PutUint16(blk[8:10], 512)
		blk[14] = 0x01
		for i := 20; i < 20+512; i++ {
			blk[i] = byte((pos*19 + i*7) & 0xFF)
		}
		allMembers[pos] = blk
		tbl := &gfMul[co[pos]]
		for i := 0; i < fecBlockSize; i++ {
			parity[i] ^= tbl[blk[i]]
		}
	}

	// Verify every single leave-one-out position reconstructs byte-identically.
	for dropPos := 0; dropPos < groupSize; dropPos++ {
		tracker := newFECTracker()
		var rebuilt []byte
		for pos := 0; pos < groupSize; pos++ {
			if pos == dropPos {
				continue
			}
			frame := make([]byte, 44+20+512)
			frame[28] = 0x0c
			binary.LittleEndian.PutUint16(frame[36:38], 7) // group no 7
			frame[38] = byte(pos)
			frame[39] = groupSize
			copy(frame[44:], allMembers[pos][:20+512])
			if r := tracker.Note(frame); r != nil {
				t.Fatalf("unexpected early rebuild at pos=%d", pos)
			}
		}
		pFrame := make([]byte, 64+fecBlockSize)
		pFrame[28] = 0x0c
		binary.LittleEndian.PutUint16(pFrame[36:38], 7)
		pFrame[38] = groupSize
		pFrame[39] = groupSize
		binary.LittleEndian.PutUint16(pFrame[52:54], fecBlockSize)
		copy(pFrame[64:], parity)

		rebuilt = tracker.Note(pFrame)
		if rebuilt == nil {
			t.Fatalf("failed to rebuild dropped pos=%d", dropPos)
		}
		if !bytes.Equal(rebuilt[44:], allMembers[dropPos][:20+512]) {
			t.Fatalf("rebuilt bytes mismatch for dropped pos=%d", dropPos)
		}
	}
}

func TestCodecDetectionAndADTS(t *testing.T) {
	// H.264 keyframe (SPS 0x67, PPS 0x68, IDR 0x65)
	h264KF := []byte{
		0, 0, 0, 1, 0x67, 0x42, 0xe0, 0x1f,
		0, 0, 0, 1, 0x68, 0xce, 0x38, 0x80,
		0, 0, 0, 1, 0x65, 0x88, 0x84, 0x21,
	}
	if c := DetectVideoCodec(h264KF); c != CodecH264 {
		t.Fatalf("expected h264, got %q", c)
	}
	if !IsVideoKeyframe(h264KF, CodecH264) {
		t.Fatal("expected h264 keyframe")
	}

	// H.264 P-slice starting with 0x41 must NOT alias HEVC VPS!
	h264P := []byte{0, 0, 0, 1, 0x41, 0x9a, 0x02, 0x03}
	if c := DetectVideoCodec(h264P); c != CodecUnknown {
		t.Fatalf("H.264 P-slice 0x41 should be ambiguous/unknown, not %q", c)
	}

	// HEVC keyframe (VPS 0x40 0x01, SPS 0x42 0x01, PPS 0x44 0x01, IDR 0x26 0x01)
	hevcKF := []byte{
		0, 0, 0, 1, 0x40, 0x01, 0x0c, 0x01,
		0, 0, 0, 1, 0x42, 0x01, 0x01, 0x01,
		0, 0, 0, 1, 0x44, 0x01, 0xc1, 0x72,
		0, 0, 0, 1, 0x26, 0x01, 0xaf, 0x00,
	}
	if c := DetectVideoCodec(hevcKF); c != CodecHEVC {
		t.Fatalf("expected hevc, got %q", c)
	}
	if !IsVideoKeyframe(hevcKF, CodecHEVC) {
		t.Fatal("expected hevc keyframe")
	}

	// ADTS wrap & strip roundtrip using ffmpeg-verified silent frame.
	raw, ok := StripADTS(SilentAAC16kMonoADTS)
	if !ok || len(raw) != 4 {
		t.Fatalf("StripADTS failed: ok=%v len=%d", ok, len(raw))
	}
	rewrapped, err := WrapADTS(raw, 16000, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rewrapped, SilentAAC16kMonoADTS) {
		t.Fatalf("WrapADTS mismatch:\n got: %x\nwant: %x", rewrapped, SilentAAC16kMonoADTS)
	}
}

func TestModularUnwrap(t *testing.T) {
	if got := UnwrapIndex(0, 65535); got != 65536 {
		t.Fatalf("UnwrapIndex(0, 65535) = %d, want 65536", got)
	}
	if got := UnwrapIndexBack(65535, 65537); got != 65535 {
		t.Fatalf("UnwrapIndexBack(65535, 65537) = %d, want 65535", got)
	}
}
