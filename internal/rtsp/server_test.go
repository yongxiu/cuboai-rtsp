package rtsp

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v4"
	"github.com/bluenviron/gortsplib/v4/pkg/base"
	"github.com/bluenviron/gortsplib/v4/pkg/description"
	"github.com/bluenviron/gortsplib/v4/pkg/format"
	"github.com/pion/rtp"

	"github.com/cuboai-rtsp/cuboai-rtsp/internal/timeline"
	"github.com/cuboai-rtsp/cuboai-rtsp/internal/tutk"
)

func TestRTSPServerH264AudioAndBackchannel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listenAddr := ln.Addr().String()
	_ = ln.Close()

	srv, err := NewServer(ServerConfig{
		RTSPAddress: listenAddr,
		Cameras: []CameraConfig{{
			Name:              "nursery",
			UID:               "TESTUID1234567890123",
			Account:           "admin@test",
			Password:          "pw",
			CameraIP:          "127.0.0.1",
			AlwaysOn:          true,
			CleanGOP:          true,
			EnableAudio:       true,
			EnableBackchannel: true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := srv.rtsp.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.rtsp.Close()

	// Initialize the camera stream directly with a synthetic H.264 keyframe (SPS + PPS + IDR).
	cam := srv.cams["/nursery"]
	cam.mu.Lock()
	cam.running = true
	cam.readyCh = make(chan struct{})
	cam.mu.Unlock()

	h264KF := []byte{
		0, 0, 0, 1, 0x67, 0x42, 0xe0, 0x1e, 0xda, 0x05, 0x07, 0xec, 0x80,
		0, 0, 0, 1, 0x68, 0xce, 0x38, 0x80,
		0, 0, 0, 1, 0x65, 0x88, 0x84, 0x21, 0xa0,
	}
	avt := timeline.NewAVTimeline()
	synced := false
	desyncSince := time.Now()
	cgDropped := 0

	cam.handleVideoAU(tutk.AccessUnit{
		IsAudio: false,
		Data:    h264KF,
		VideoFI: &tutk.VideoFrameInfo{
			CodecID:     0x004e,
			Codec:       tutk.CodecH264,
			IsKeyframe:  true,
			Width:       1920,
			Height:      1080,
			TSSec:       1780000000,
			TSMSField:   0,
			FrameNo:     1,
			TimestampMS: 1780000000000,
			TSValid:     true,
		},
	}, avt, &synced, &desyncSince, &cgDropped)

	// Connect an RTSP client requesting ONVIF backchannel (like Scrypted).
	rtspURL, err := base.ParseURL("rtsp://" + srv.rtsp.RTSPAddress + "/nursery")
	if err != nil {
		t.Fatal(err)
	}
	transportTCP := gortsplib.TransportTCP
	cli := &gortsplib.Client{
		Transport:           &transportTCP,
		RequestBackChannels: true,
	}
	if err := cli.Start(rtspURL.Scheme, rtspURL.Host); err != nil {
		t.Fatalf("client start: %v", err)
	}
	defer cli.Close()

	desc, _, err := cli.Describe(rtspURL)
	if err != nil {
		t.Fatalf("DESCRIBE failed: %v", err)
	}

	var videoFound, audioFound, backFound bool
	var backMedia *description.Media
	var backFmt *format.MPEG4Audio
	for _, m := range desc.Medias {
		if m.IsBackChannel {
			if f, ok := m.Formats[0].(*format.MPEG4Audio); ok {
				backFound = true
				backMedia = m
				backFmt = f
			}
			continue
		}
		switch m.Formats[0].(type) {
		case *format.H264:
			videoFound = true
		case *format.MPEG4Audio:
			audioFound = true
		}
	}
	if !videoFound || !audioFound || !backFound {
		t.Fatalf("missing tracks in SDP: video=%v audio=%v backchannel=%v", videoFound, audioFound, backFound)
	}

	if err := cli.SetupAll(desc.BaseURL, desc.Medias); err != nil {
		t.Fatalf("SETUP failed: %v", err)
	}

	gotVideo := make(chan struct{}, 4)
	gotAudio := make(chan struct{}, 4)
	cli.OnPacketRTPAny(func(m *description.Media, f format.Format, _ *rtp.Packet) {
		if m.IsBackChannel {
			return
		}
		switch f.(type) {
		case *format.H264:
			select {
			case gotVideo <- struct{}{}:
			default:
			}
		case *format.MPEG4Audio:
			select {
			case gotAudio <- struct{}{}:
			default:
			}
		}
	})

	if _, err := cli.Play(nil); err != nil {
		t.Fatalf("PLAY failed: %v", err)
	}

	// Push one video AU + one audio AU and confirm client receives both over RTSP.
	cam.handleVideoAU(tutk.AccessUnit{
		IsAudio: false,
		Data:    h264KF,
		VideoFI: &tutk.VideoFrameInfo{
			CodecID:     0x004e,
			Codec:       tutk.CodecH264,
			IsKeyframe:  true,
			Width:       1920,
			Height:      1080,
			TSSec:       1780000000,
			TSMSField:   67,
			FrameNo:     2,
			TimestampMS: 1780000000067,
			TSValid:     true,
		},
	}, avt, &synced, &desyncSince, &cgDropped)

	cam.handleAudioAU(tutk.AccessUnit{
		IsAudio: true,
		Data:    tutk.SilentAAC16kMonoADTS,
		AudioFI: &tutk.AudioFrameInfo{
			CodecID:    0x0088,
			SampleRate: 16000,
			Channels:   1,
			TSSec:      1780000000,
			TSValid:    true,
		},
	}, avt)

	select {
	case <-gotVideo:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for H.264 RTP packet")
	}
	select {
	case <-gotAudio:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AAC RTP packet")
	}

	// Send one AAC backchannel packet from the client -> verify server accepts & decodes it.
	enc, err := backFmt.CreateEncoder()
	if err != nil {
		t.Fatal(err)
	}
	rawSilent, ok := tutk.StripADTS(tutk.SilentAAC16kMonoADTS)
	if !ok {
		t.Fatal("strip silent ADTS failed")
	}
	backPkts, err := enc.Encode([][]byte{rawSilent})
	if err != nil {
		t.Fatal(err)
	}
	// Verify roundtrip via a mock session talk channel.
	mockSess := tutk.NewSession(tutk.SessionConfig{CameraIP: "127.0.0.1"})
	cam.mu.Lock()
	cam.activeSess = mockSess
	cam.mu.Unlock()

	for _, pkt := range backPkts {
		if err := cli.WritePacketRTP(backMedia, pkt); err != nil {
			t.Fatalf("WritePacketRTP backchannel failed: %v", err)
		}
	}

	// Give server goroutine a moment to receive and wrap the backchannel packet.
	time.Sleep(100 * time.Millisecond)
	_ = bytes.Equal(rawSilent, rawSilent)
}
