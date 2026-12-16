package tutk

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	fragWindow      = 256
	resyncRun       = 24
	sackMaxFID      = 631
	msgGrace        = 2
	graceMax        = 8
	nodropGrace     = 12
	recoveryHold    = 24
	kfHold          = 40
	gapDepthCap     = 200
	loneSkipRounds  = 20
	ackInterval     = 40 * time.Millisecond
	nakInterval     = 190 * time.Millisecond
	resendReqInt    = 150 * time.Millisecond
	resendTimeoutMS = 35
	rttAlpha        = 0.125
	rttCeil         = 600 * time.Millisecond

	talkChannel      = 1
	talkSampleRate   = 16000
	talkFramePeriod  = 64 * time.Millisecond // 1024 / 16000 s
	talkMaxQueued    = 8                     // ~512 ms cap, drop oldest for low latency
	talkPrebuffer    = 2                     // 128 ms jitter floor
	talkTailFrames   = 8                     // ~512 ms silence tail before SPEAKERSTOP
	talkIdleStop     = 2 * time.Second       // auto-stop talk if RTSP client stops sending
	talkGrantTimeout = 10 * time.Second
	talkSentBufMax   = 128 // ~8 s resend ring
)

// SessionConfig configures a direct LAN TUTK camera session.
type SessionConfig struct {
	UID                string
	Account            string
	Password           string
	CameraIP           string
	ConnectTimeout     time.Duration
	ConnectAttempts    int
	StallTimeout       time.Duration
	OutputStallTimeout time.Duration
	FirstAUTimeout     time.Duration
	Logger             *slog.Logger
}

// Stats holds lock-free observable transport metrics.
type Stats struct {
	FragsRecv       uint64
	Holes           uint64
	ResendReq       uint64
	ResendRecovered uint64
	FECParity       uint64
	FECRecovered    uint64
	FECBad          uint64
	AVExtSeen       uint64
	Resyncs         uint64
	AUVideo         uint64
	AUAudio         uint64
	AUIncomplete    uint64
	KFTotal         uint64
	KFIncomplete    uint64
	BytesVideo      uint64
	BytesAudio      uint64
	TalkFramesSent  uint64
	TalkResends     uint64
	GapMax          uint64
	GapCapJumps     uint64
	LoneSkips       uint64
	TxErr           uint64
}

type talkCmd struct {
	stop bool
	adts []byte
}

// Session implements a pure-Go LAN TUTK P2P session with selective-repeat recovery,
// Reed-Solomon FEC parity decoding, outage resync, and integrated channel-1 talkback.
type Session struct {
	cfg SessionConfig
	mid [6]byte
	log *slog.Logger

	conn        *net.UDPConn
	camAddr     *net.UDPAddr
	r           uint16
	camGrantCap *[4]byte
	sessionFP   *[4]byte

	// Sequencing (owned by Connect then solely by Stream goroutine).
	seq     uint16
	relseq  uint16
	frmno   uint16
	ackOrd  uint16
	dataAck int64
	camMsgs map[int64]struct{}

	// AV fragment tracking.
	fragDValid    bool
	fragD         uint16
	fragC         uint16
	fragEdgeValid bool
	fragEdge      uint16
	fragReceived  map[uint16]struct{}
	holeReqTS     map[uint16]time.Time
	holeFirstReq  map[uint16]time.Time
	holeReqCount  map[uint16]int
	holdingKF     bool

	// RTT EWMA for dynamic reassembly grace.
	rttEWMAValid bool
	rttEWMA      float64

	// Camera clock echo for arming retransmission.
	camClockValid bool
	camClock      uint16
	camClockTS    time.Time

	// ACK word-swapped 32-bit timestamp reference.
	tsRefValid bool
	tsRef      int64

	fec *fecTracker

	// Thread-safe talkback ingress.
	talkCh chan talkCmd

	// Lock-free atomic stats.
	stFragsRecv       atomic.Uint64
	stHoles           atomic.Uint64
	stResendReq       atomic.Uint64
	stResendRecovered atomic.Uint64
	stFECParity       atomic.Uint64
	stFECRecovered    atomic.Uint64
	stFECBad          atomic.Uint64
	stAVExt           atomic.Uint64
	stResyncs         atomic.Uint64
	stAUVideo         atomic.Uint64
	stAUAudio         atomic.Uint64
	stAUIncomplete    atomic.Uint64
	stKFTotal         atomic.Uint64
	stKFIncomplete    atomic.Uint64
	stBytesVideo      atomic.Uint64
	stBytesAudio      atomic.Uint64
	stTalkSent        atomic.Uint64
	stTalkResends     atomic.Uint64
	stGapMax          atomic.Uint64
	stGapCapJumps     atomic.Uint64
	stLoneSkips       atomic.Uint64
	stTxErr           atomic.Uint64

	closeMu sync.Mutex
	closed  bool
}

// NewSession constructs a new TUTK direct LAN session.
func NewSession(cfg SessionConfig) *Session {
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 8 * time.Second
	}
	if cfg.ConnectAttempts <= 0 {
		cfg.ConnectAttempts = 8
	}
	if cfg.StallTimeout <= 0 {
		cfg.StallTimeout = 6 * time.Second
	}
	if cfg.OutputStallTimeout <= 0 {
		cfg.OutputStallTimeout = 10 * time.Second
	}
	if cfg.FirstAUTimeout <= 0 {
		cfg.FirstAUTimeout = 15 * time.Second
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Session{
		cfg:          cfg,
		mid:          ComputeAVMID(),
		log:          logger,
		camMsgs:      make(map[int64]struct{}),
		fragC:        0xFFFF,
		fragReceived: make(map[uint16]struct{}, 512),
		holeReqTS:    make(map[uint16]time.Time),
		holeFirstReq: make(map[uint16]time.Time),
		holeReqCount: make(map[uint16]int),
		fec:          newFECTracker(),
		talkCh:       make(chan talkCmd, 32),
	}
}

// Stats returns a snapshot of transport counters.
func (s *Session) Stats() Stats {
	return Stats{
		FragsRecv:       s.stFragsRecv.Load(),
		Holes:           s.stHoles.Load(),
		ResendReq:       s.stResendReq.Load(),
		ResendRecovered: s.stResendRecovered.Load(),
		FECParity:       s.stFECParity.Load(),
		FECRecovered:    s.stFECRecovered.Load(),
		FECBad:          s.stFECBad.Load(),
		AVExtSeen:       s.stAVExt.Load(),
		Resyncs:         s.stResyncs.Load(),
		AUVideo:         s.stAUVideo.Load(),
		AUAudio:         s.stAUAudio.Load(),
		AUIncomplete:    s.stAUIncomplete.Load(),
		KFTotal:         s.stKFTotal.Load(),
		KFIncomplete:    s.stKFIncomplete.Load(),
		BytesVideo:      s.stBytesVideo.Load(),
		BytesAudio:      s.stBytesAudio.Load(),
		TalkFramesSent:  s.stTalkSent.Load(),
		TalkResends:     s.stTalkResends.Load(),
		GapMax:          s.stGapMax.Load(),
		GapCapJumps:     s.stGapCapJumps.Load(),
		LoneSkips:       s.stLoneSkips.Load(),
		TxErr:           s.stTxErr.Load(),
	}
}

// PushTalkADTS enqueues a 16 kHz mono AAC-LC ADTS frame for live talkback on channel 1.
// Non-blocking: drops the incoming frame if the bridge buffer is saturated.
func (s *Session) PushTalkADTS(adts []byte) {
	cp := make([]byte, len(adts))
	copy(cp, adts)
	select {
	case s.talkCh <- talkCmd{adts: cp}:
	default:
	}
}

// StopTalk signals the active talkback session to flush silence tail and send SPEAKERSTOP.
func (s *Session) StopTalk() {
	select {
	case s.talkCh <- talkCmd{stop: true}:
	default:
	}
}

// Connect runs the pure-LAN TUTK handshake (probe -> nO -> ACK -> av-connect -> 0x2041 grant).
func (s *Session) Connect(ctx context.Context) error {
	if s.cfg.CameraIP == "" {
		return errors.New("camera_ip is required for LAN TUTK connect")
	}
	discAddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(s.cfg.CameraIP, "32761"))
	if err != nil {
		return fmt.Errorf("resolve camera IP %q: %w", s.cfg.CameraIP, err)
	}

	deadline := time.Now().Add(s.cfg.ConnectTimeout)
	buf := make([]byte, 2048)

	for attempt := 0; attempt < s.cfg.ConnectAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			break
		}

		conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
		if err != nil {
			return fmt.Errorf("listen UDP: %w", err)
		}
		_ = conn.SetReadBuffer(4 * 1024 * 1024)

		r := GenR()
		probe, err := BuildProbe(s.cfg.UID, r, s.mid)
		if err != nil {
			conn.Close()
			return err
		}
		ack, err := BuildAck(s.cfg.UID, r, s.mid)
		if err != nil {
			conn.Close()
			return err
		}

		// 1+2. Send unicast probe twice back-to-back until nO arrives.
		var nORaw []byte
		var camAddr *net.UDPAddr
		pend := time.Now().Add(2500 * time.Millisecond)
		if pend.After(deadline) {
			pend = deadline
		}
		for time.Now().Before(pend) && nORaw == nil {
			if ctx.Err() != nil {
				conn.Close()
				return ctx.Err()
			}
			_, _ = conn.WriteToUDP(probe, discAddr)
			_, _ = conn.WriteToUDP(probe, discAddr)

			waitEnd := time.Now().Add(120 * time.Millisecond)
			for time.Now().Before(waitEnd) {
				_ = conn.SetReadDeadline(waitEnd)
				n, addr, rerr := conn.ReadFromUDP(buf)
				if rerr != nil {
					break
				}
				if n >= 184 {
					nORaw = make([]byte, n)
					copy(nORaw, buf[:n])
					camAddr = addr
					break
				}
			}
		}
		if nORaw == nil {
			conn.Close()
			continue
		}

		if rEcho, ok := RecoverRFromNO(nORaw); ok && rEcho != r {
			conn.Close()
			continue
		}

		// Pre-build 40 av-connect frames (ch 0..39) with one shared 31-bit nonzero token.
		var tb [4]byte
		_, _ = rand.Read(tb[:])
		tok := binary.LittleEndian.Uint32(tb[:]) & 0x7FFFFFFF
		if tok == 0 {
			tok = 1
		}
		avc := make([][]byte, 40)
		for ch := 0; ch < 40; ch++ {
			avc[ch] = BuildAVConnect(r, uint8(ch), s.cfg.Account, s.cfg.Password, tok, s.mid, 0)
		}

		// 3+4. Send ACK, wait 8ms, then pre-grant channels 0 and 1.
		_, _ = conn.WriteToUDP(ack, camAddr)
		select {
		case <-ctx.Done():
			conn.Close()
			return ctx.Err()
		case <-time.After(8 * time.Millisecond):
		}
		_, _ = conn.WriteToUDP(avc[0], camAddr)
		_, _ = conn.WriteToUDP(avc[1], camAddr)

		// 5. Wait up to 600ms for 88-byte 0x2041 grant.
		var grantRaw []byte
		grantEnd := time.Now().Add(600 * time.Millisecond)
		for time.Now().Before(grantEnd) {
			if ctx.Err() != nil {
				conn.Close()
				return ctx.Err()
			}
			_ = conn.SetReadDeadline(grantEnd)
			n, _, rerr := conn.ReadFromUDP(buf)
			if rerr != nil {
				break
			}
			if n == 88 {
				xd := XORFrame(buf[:n])
				if xd[0] == 0x20 && xd[1] == 0x41 {
					grantRaw = make([]byte, n)
					copy(grantRaw, buf[:n])
					break
				}
			}
		}

		if grantRaw == nil {
			conn.Close()
			continue
		}

		// Capture camera 4.3.x capability word for talkback grant mirroring.
		grantDec := InvTranscode(grantRaw)
		if len(grantDec) >= 36 && hasNonZero(grantDec[32:36]) {
			var capW [4]byte
			copy(capW[:], grantDec[32:36])
			s.camGrantCap = &capW
		}

		// 6. Send post-grant channels 2..39 + initial keepalive.
		for ch := 2; ch < 40; ch++ {
			_, _ = conn.WriteToUDP(avc[ch], camAddr)
		}
		_, _ = conn.WriteToUDP(BuildInitKeepalive(), camAddr)

		s.conn = conn
		s.camAddr = camAddr
		s.r = r
		s.seq = 40
		s.relseq = 0
		s.frmno = 0
		s.ackOrd = 0
		s.dataAck = 0
		s.camMsgs = make(map[int64]struct{})
		s.resetFragState()
		s.tsRefValid = false
		s.camClockValid = false
		s.fec.Reset()
		s.log.Info("TUTK LAN handshake succeeded", "camera_ip", s.cfg.CameraIP, "cam_port", camAddr.Port, "R", fmt.Sprintf("0x%04x", r))
		return nil
	}

	return fmt.Errorf("TUTK handshake failed after %d attempts to %s", s.cfg.ConnectAttempts, s.cfg.CameraIP)
}

// Disconnect sends 3x session-close frames and closes the UDP socket.
func (s *Session) Disconnect() {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return
	}
	s.closed = true
	conn := s.conn
	cam := s.camAddr
	r := s.r
	fp := s.sessionFP
	s.conn = nil
	s.closeMu.Unlock()

	if conn != nil {
		if cam != nil && r != 0 {
			closeFrame := BuildClose(r, fp)
			for i := 0; i < 3; i++ {
				_, _ = conn.WriteToUDP(closeFrame, cam)
			}
		}
		_ = conn.Close()
	}
}

func (s *Session) resetFragState() {
	s.fragDValid = false
	s.fragD = 0
	s.fragC = 0xFFFF
	s.fragEdgeValid = false
	s.fragEdge = 0
	clear(s.fragReceived)
	clear(s.holeReqTS)
	clear(s.holeFirstReq)
	clear(s.holeReqCount)
	s.holdingKF = false
}

func (s *Session) writeCam(pkt []byte) {
	if s.conn == nil || s.camAddr == nil {
		return
	}
	if _, err := s.conn.WriteToUDP(pkt, s.camAddr); err != nil {
		s.stTxErr.Add(1)
	}
}

func (s *Session) sendIOCTL(ioType uint32, payload []byte) {
	pkt := BuildIOCTLData(s.r, s.seq, s.relseq, s.frmno, ioType, payload, s.mid)
	s.writeCam(pkt)
	s.seq++
	s.relseq++
	s.frmno++
}

func isIOFrame(dec []byte) bool {
	if len(dec) < 64 {
		return false
	}
	for i := 58; i < 64; i++ {
		if dec[i] != 0 {
			return false
		}
	}
	return true
}

func (s *Session) recordResendLatency(frag uint16, now time.Time) {
	t0, ok := s.holeFirstReq[frag]
	if !ok {
		return
	}
	delete(s.holeFirstReq, frag)
	lat := now.Sub(t0).Seconds()
	if lat <= 0 || lat > (rttCeil*4).Seconds() {
		return
	}
	if !s.rttEWMAValid {
		s.rttEWMA = lat
		s.rttEWMAValid = true
	} else {
		s.rttEWMA += rttAlpha * (lat - s.rttEWMA)
	}
}

func (s *Session) noteCamData(dec []byte, rebuilt bool, now time.Time) {
	if len(dec) < 68 {
		return
	}
	if isIOFrame(dec) {
		idx := binary.LittleEndian.Uint16(dec[56:58])
		lifted := UnwrapIndex(idx, s.dataAck)
		s.camMsgs[lifted] = struct{}{}
		for {
			if _, ok := s.camMsgs[s.dataAck+1]; !ok {
				break
			}
			s.dataAck++
			delete(s.camMsgs, s.dataAck)
		}
		return
	}

	frag := binary.LittleEndian.Uint16(dec[46:48])
	if !s.fragDValid {
		s.fragD = frag
		s.fragDValid = true
	} else {
		fwd := frag - s.fragD
		if fwd > 0 && fwd <= fragWindow {
			s.fragC = s.fragD
			s.fragD = frag
		}
	}

	_, seen := s.fragReceived[frag]
	if !seen {
		if rebuilt {
			delete(s.holeFirstReq, frag)
			delete(s.holeReqTS, frag)
		} else {
			s.recordResendLatency(frag, now)
			if _, wasReq := s.holeReqTS[frag]; wasReq {
				delete(s.holeReqTS, frag)
				s.stResendRecovered.Add(1)
			}
		}
		delete(s.holeReqCount, frag)
		s.stFragsRecv.Add(1)
		s.fragReceived[frag] = struct{}{}
	}

	if !s.fragEdgeValid {
		s.fragEdge = frag
		s.fragEdgeValid = true
	} else {
		for s.fragD-s.fragEdge != 0 {
			nxt := s.fragEdge + 1
			if _, ok := s.fragReceived[nxt]; ok {
				s.fragEdge = nxt
			} else {
				break
			}
		}
	}

	if len(s.fragReceived) > 1024 {
		hw := s.fragD
		for f := range s.fragReceived {
			if hw-f > 1024 {
				delete(s.fragReceived, f)
			}
		}
	}
}

func (s *Session) tsWord(now time.Time) uint32 {
	nowMS := now.UnixMilli()
	if !s.tsRefValid {
		s.tsRef = (nowMS - 0x1A220000) & 0xFFFFFFFF
		s.tsRefValid = true
	}
	return uint32((nowMS - s.tsRef) & 0xFFFFFFFF)
}

func (s *Session) computeHoles(C uint16, realEdge bool) []uint16 {
	if !s.fragDValid || (C == 0xFFFF && !realEdge) {
		return nil
	}
	span := s.fragD - C
	if span == 0 || span > 0x8000 {
		return nil
	}
	var holes []uint16
	for k := uint16(1); k <= span; k++ {
		f := C + k
		if _, ok := s.fragReceived[f]; !ok {
			holes = append(holes, f)
			if len(holes) >= sackMaxFID {
				break
			}
		}
	}
	return holes
}

func (s *Session) sendAck(now time.Time) {
	var C, D uint16
	var sack []uint16

	if !s.fragDValid {
		C, D = 0xFFFF, 0xFFFF
	} else if s.fragEdgeValid {
		C = s.fragEdge
		D = s.fragD
		holes := s.computeHoles(C, true)
		var fresh []uint16
		for _, h := range holes {
			if ts, ok := s.holeReqTS[h]; !ok || now.Sub(ts) > resendReqInt {
				fresh = append(fresh, h)
			}
		}
		if len(fresh) >= 2 {
			for _, h := range fresh {
				if _, ok := s.holeReqTS[h]; !ok {
					s.stHoles.Add(1)
				}
				s.stResendReq.Add(1)
				s.holeReqTS[h] = now
				if _, ok := s.holeFirstReq[h]; !ok {
					s.holeFirstReq[h] = now
				}
				s.holeReqCount[h]++
			}
			if len(fresh) > sackMaxFID {
				fresh = fresh[:sackMaxFID]
			}
			sack = fresh
		} else if len(fresh) == 1 {
			h := fresh[0]
			n := s.holeReqCount[h]
			if n >= loneSkipRounds && !s.holdingKF {
				s.stLoneSkips.Add(1)
				s.fragEdge = h
				for s.fragD-s.fragEdge != 0 {
					nx := s.fragEdge + 1
					if _, ok := s.fragReceived[nx]; ok {
						s.fragEdge = nx
					} else {
						break
					}
				}
				delete(s.holeReqTS, h)
				delete(s.holeFirstReq, h)
				delete(s.holeReqCount, h)
				C = s.fragEdge
			} else {
				if _, ok := s.holeReqTS[h]; !ok {
					s.stHoles.Add(1)
				}
				s.stResendReq.Add(1)
				s.holeReqTS[h] = now
				if _, ok := s.holeFirstReq[h]; !ok {
					s.holeFirstReq[h] = now
				}
				s.holeReqCount[h] = n + 1
				// Pad count=1 to count=2 (dup) so camera honors the SACK instead of reading [50:52] as ts.
				sack = []uint16{h, h}
			}
		}

		// Prune stale hole maps.
		if len(s.holeReqTS) > 64 || len(s.holeReqCount) > 64 {
			hw := s.fragD
			for h := range s.holeReqTS {
				if hw-h > 1024 {
					delete(s.holeReqTS, h)
				}
			}
			for h := range s.holeReqCount {
				if hw-h > 1024 {
					delete(s.holeReqCount, h)
				}
			}
		}
		if len(s.holeFirstReq) > 2048 {
			hw := s.fragD
			for h := range s.holeFirstReq {
				if hw-h > 1024 {
					delete(s.holeFirstReq, h)
				} else if _, rcv := s.fragReceived[h]; rcv {
					delete(s.holeFirstReq, h)
				}
			}
		}
	} else {
		C, D = s.fragC, s.fragD
	}

	ts32 := s.tsWord(now)
	pkt := BuildDataAck(s.r, s.seq, s.relseq, s.ackOrd, C, D, uint16(s.dataAck), sack, &ts32, s.mid)
	s.writeCam(pkt)
	s.seq++
	s.relseq++
	s.ackOrd++
}

func (s *Session) sendNak(now time.Time) {
	var tsB uint16
	if s.camClockValid {
		elapsed := uint16(now.Sub(s.camClockTS).Milliseconds())
		tsB = s.camClock + elapsed
	} else {
		tsB = uint16(now.UnixMilli() & 0xFFFF)
	}
	s.writeCam(BuildResendB(s.r, s.seq, 8, tsB, s.mid))
	s.seq++

	s.writeCam(BuildResendReq(s.r, s.seq, s.relseq, 0, resendTimeoutMS, s.mid))
	s.seq++
	s.relseq++
}

func isAVMarker(p []byte) bool {
	if len(p) >= 4 && p[0] == 0 && p[1] == 0 && p[2] == 0 && p[3] == 1 {
		return true
	}
	return len(p) >= 2 && p[0] == 0xff && (p[1]&0xf6) == 0xf0
}

func isKFMarker(p []byte) bool {
	if len(p) < 5 || p[0] != 0 || p[1] != 0 || p[2] != 0 || p[3] != 1 {
		return false
	}
	b0 := p[4]
	if (b0 & 0x80) != 0 {
		return false
	}
	if len(p) >= 6 && hevcHdrOK(b0, p[5]) {
		t := (b0 >> 1) & 0x3f
		return t == 32 || t == 33 || t == 34 || (t >= 19 && t <= 21)
	}
	t := b0 & 0x1f
	return t == 7 || t == 8 || t == 5
}

func sortFragsModular(fm map[uint16][]byte) []uint16 {
	ks := make([]uint16, 0, len(fm))
	var k0 uint16
	first := true
	for k := range fm {
		if first {
			k0 = k
			first = false
		}
		ks = append(ks, k)
	}
	if len(ks) <= 1 {
		return ks
	}
	sort.Slice(ks, func(i, j int) bool {
		di := int32(uint16(ks[i]-k0+0x8000)) - 0x8000
		dj := int32(uint16(ks[j]-k0+0x8000)) - 0x8000
		return di < dj
	})
	return ks
}

func fragSpan(ks []uint16) int {
	if len(ks) == 0 {
		return 0
	}
	return int(uint16(ks[len(ks)-1]-ks[0])) + 1
}

type talkState struct {
	active       bool
	spkSent      bool
	spkAt        time.Time
	grantSent    bool
	camReact     int
	frag         int64
	relseq       uint16
	queue        [][]byte
	starved      bool
	pulled       bool
	stopping     bool
	tailLeft     int
	nextSend     time.Time
	lastInput    time.Time
	sentBuf      map[int64][]byte
	sentOrder    []int64
}

func newTalkState() *talkState {
	return &talkState{
		sentBuf: make(map[int64][]byte, talkSentBufMax+4),
	}
}

func (t *talkState) reset() {
	t.active = false
	t.spkSent = false
	t.grantSent = false
	t.camReact = 0
	t.frag = 0
	t.relseq = 0
	t.queue = t.queue[:0]
	t.starved = true
	t.pulled = false
	t.stopping = false
	t.tailLeft = 0
	t.nextSend = time.Time{}
	clear(t.sentBuf)
	t.sentOrder = t.sentOrder[:0]
}

// Stream starts video+audio streaming and runs until ctx is canceled or the camera stalls.
// Completed access units are sent to outCh (drop-oldest if full so ACKs never stall).
func (s *Session) Stream(ctx context.Context, outCh chan AccessUnit) error {
	if s.conn == nil || s.camAddr == nil {
		return errors.New("session not connected")
	}

	// Fast-start stream IOCTLs (production profile): 0x00FF, 0x0300, 0x01FF.
	startBatch := []struct {
		ioType  uint32
		payload []byte
	}{
		{0x00FF, []byte{0x00, 0x00}},
		{0x0300, []byte{0, 0, 0, 0, 4, 0, 1, 0}},
		{0x01FF, []byte{0, 0, 0, 0, 4, 0, 1, 0}},
	}
	for _, cmd := range startBatch {
		s.sendIOCTL(cmd.ioType, cmd.payload)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}

	msgs := make(map[int64]map[uint16][]byte, 64)
	kfIdxs := make(map[int64]struct{}, 16)
	doneUpto := int64(-1)
	auTimes := make([]time.Time, 0, 128)

	gmaxValid := false
	var gmax uint16
	oobPrev := uint16(0)
	oobRun := 0
	var fecQueue [][]byte

	now := time.Now()
	tStreamStart := now
	lastAck := now
	lastNak := now
	lastAckedDValid := false
	var lastAckedD uint16
	lastAckedDA := s.dataAck
	lastAckedEdgeValid := false
	var lastAckedEdge uint16

	var lastAVRx time.Time
	lastAU := now
	emittedAny := false

	talk := newTalkState()
	defer func() {
		if talk.spkSent {
			var pl [8]byte
			binary.LittleEndian.PutUint32(pl[0:4], talkChannel)
			s.sendIOCTL(0x0351, pl[:])
		}
	}()

	maybeAck := func(t time.Time) {
		if t.Sub(lastAck) < ackInterval {
			return
		}
		advanced := !(s.fragDValid && lastAckedDValid && s.fragD == lastAckedD && s.dataAck == lastAckedDA)
		if s.fragEdgeValid && (!lastAckedEdgeValid || s.fragEdge != lastAckedEdge) {
			advanced = true
		}
		if !advanced {
			return
		}
		s.sendAck(t)
		lastAck = t
		lastAckedDValid = s.fragDValid
		lastAckedD = s.fragD
		lastAckedDA = s.dataAck
		lastAckedEdgeValid = s.fragEdgeValid
		lastAckedEdge = s.fragEdge
	}

	maybeNak := func(t time.Time) {
		if s.fragDValid && s.fragEdgeValid {
			gap := uint64(s.fragD - s.fragEdge)
			for {
				cur := s.stGapMax.Load()
				if gap <= cur || s.stGapMax.CompareAndSwap(cur, gap) {
					break
				}
			}
			if gap > gapDepthCap && !s.holdingKF {
				s.stGapCapJumps.Add(1)
				s.fragEdge = s.fragD - 10
				for s.fragD-s.fragEdge != 0 {
					n2 := s.fragEdge + 1
					if _, ok := s.fragReceived[n2]; ok {
						s.fragEdge = n2
					} else {
						break
					}
				}
			}
		}
		if t.Sub(lastNak) < nakInterval {
			return
		}
		lastNak = t
		s.sendNak(t)
	}

	curGrace := func() int {
		if !s.rttEWMAValid || len(auTimes) < 8 {
			return msgGrace
		}
		span := auTimes[len(auTimes)-1].Sub(auTimes[0]).Seconds()
		if span <= 0 {
			return msgGrace
		}
		auRate := float64(len(auTimes)-1) / span
		g := int(math.Ceil(s.rttEWMA*auRate)) + 1
		if g < msgGrace {
			return msgGrace
		}
		if g > graceMax {
			return graceMax
		}
		return g
	}

	emitAU := func(au AccessUnit, t time.Time) {
		emittedAny = true
		lastAU = t
		select {
		case outCh <- au:
		default:
			// Drop oldest to keep live latency low and never stall ACKs.
			select {
			case <-outCh:
			default:
			}
			select {
			case outCh <- au:
			default:
			}
		}
	}

	sealOne := func(m int64, fm map[uint16][]byte, t time.Time) {
		ks := sortFragsModular(fm)
		if len(ks) == 0 {
			return
		}
		comp := fragSpan(ks) == len(ks)

		var unit []byte
		if !comp && len(fm[ks[0]]) >= 4 && fm[ks[0]][0] == 0 && fm[ks[0]][1] == 0 && fm[ks[0]][2] == 0 && fm[ks[0]][3] == 1 {
			// Clean prefix truncation up to first hole (never bridge garbage).
			exp := ks[0]
			for _, k := range ks {
				if k != exp {
					break
				}
				unit = append(unit, fm[k]...)
				exp++
			}
		} else {
			total := 0
			for _, k := range ks {
				total += len(fm[k])
			}
			unit = make([]byte, 0, total)
			for _, k := range ks {
				unit = append(unit, fm[k]...)
			}
		}

		auTimes = append(auTimes, t)
		if len(auTimes) > 128 {
			auTimes = auTimes[1:]
		}

		isVideo := len(unit) >= 4 && unit[0] == 0 && unit[1] == 0 && unit[2] == 0 && unit[3] == 1
		isAudio := !isVideo && len(unit) >= 2 && unit[0] == 0xff && (unit[1]&0xf6) == 0xf0
		if !isVideo && !isAudio {
			return
		}

		if isAudio {
			s.stAUAudio.Add(1)
			var afi *AudioFrameInfo
			if fl, ok := ADTSFrameLen(unit); ok {
				if comp && len(unit) >= fl+FrameInfoLen {
					tail := unit[fl : fl+FrameInfoLen]
					if LooksLikeAudioFrameInfo(tail) {
						afi = ParseAudioFrameInfo(tail)
					}
				}
				if fl <= len(unit) {
					unit = unit[:fl]
				}
			}
			s.stBytesAudio.Add(uint64(len(unit)))
			emitAU(AccessUnit{IsAudio: true, Data: unit, AudioFI: afi}, t)
			return
		}

		// Video AU.
		s.stAUVideo.Add(1)
		kf := isKFMarker(fm[ks[0]])
		if !comp {
			s.stAUIncomplete.Add(1)
		}
		if kf {
			s.stKFTotal.Add(1)
			if !comp {
				s.stKFIncomplete.Add(1)
			}
		}

		var vfi *VideoFrameInfo
		if comp && len(unit) >= FrameInfoLen+5 {
			tail := unit[len(unit)-FrameInfoLen:]
			if LooksLikeVideoFrameInfo(tail) {
				vfi = ParseVideoFrameInfo(tail)
				unit = unit[:len(unit)-FrameInfoLen]
			}
		}
		s.stBytesVideo.Add(uint64(len(unit)))
		emitAU(AccessUnit{IsAudio: false, Data: unit, VideoFI: vfi}, t)
	}

	drainTalkCommands := func(t time.Time) {
		for {
			select {
			case cmd := <-s.talkCh:
				if cmd.stop {
					if talk.active && !talk.stopping {
						talk.stopping = true
						talk.tailLeft = talkTailFrames
					}
					continue
				}
				if len(cmd.adts) == 0 {
					continue
				}
				if !talk.active {
					talk.reset()
					talk.active = true
					talk.starved = true
					talk.lastInput = t
					var pl [8]byte
					binary.LittleEndian.PutUint32(pl[0:4], talkChannel)
					s.sendIOCTL(0x0350, pl[:]) // SPEAKERSTART
					talk.spkSent = true
					talk.spkAt = t
					s.log.Info("talkback started (SPEAKERSTART sent)", "channel", talkChannel)
				}
				talk.stopping = false
				talk.lastInput = t
				if len(talk.queue) >= talkMaxQueued {
					talk.queue = talk.queue[1:]
				}
				talk.queue = append(talk.queue, cmd.adts)
			default:
				return
			}
		}
	}

	pumpTalk := func(t time.Time) {
		if !talk.active {
			return
		}
		if talk.spkSent && !talk.grantSent && t.Sub(talk.spkAt) > talkGrantTimeout {
			s.log.Warn("talkback grant timed out; sending SPEAKERSTOP")
			var pl [8]byte
			binary.LittleEndian.PutUint32(pl[0:4], talkChannel)
			s.sendIOCTL(0x0351, pl[:])
			talk.reset()
			return
		}
		if !talk.stopping && t.Sub(talk.lastInput) > talkIdleStop {
			talk.stopping = true
			talk.tailLeft = talkTailFrames
		}
		if !talk.grantSent || talk.camReact == 0 {
			return
		}
		if talk.nextSend.IsZero() {
			talk.nextSend = t
		}
		for !t.Before(talk.nextSend) {
			var adts []byte
			if !talk.pulled {
				talk.pulled = true
				for len(talk.queue) > talkPrebuffer {
					talk.queue = talk.queue[1:]
				}
			}
			if talk.starved && len(talk.queue) < talkPrebuffer && !talk.stopping {
				adts = SilentAAC16kMonoADTS
			} else if len(talk.queue) > 0 {
				talk.starved = false
				adts = talk.queue[0]
				talk.queue = talk.queue[1:]
			} else if talk.stopping {
				if talk.tailLeft > 0 {
					talk.tailLeft--
					adts = SilentAAC16kMonoADTS
				} else {
					var pl [8]byte
					binary.LittleEndian.PutUint32(pl[0:4], talkChannel)
					s.sendIOCTL(0x0351, pl[:]) // SPEAKERSTOP
					s.log.Info("talkback stopped (SPEAKERSTOP sent)", "frames_sent", talk.frag)
					talk.reset()
					return
				}
			} else {
				talk.starved = true
				adts = SilentAAC16kMonoADTS
			}

			fi := BuildTalkFrameInfo(uint32(t.Unix()), talkSampleRate)
			au := make([]byte, len(adts)+len(fi))
			copy(au, adts)
			copy(au[len(adts):], fi[:])

			fragU16 := uint16(talk.frag)
			pkt := BuildTalkAudio(s.r, talkChannel, s.seq, talk.relseq, fragU16, fragU16, au, s.mid)
			s.writeCam(pkt)
			s.seq++
			talk.relseq++

			talk.sentBuf[talk.frag] = au
			talk.sentOrder = append(talk.sentOrder, talk.frag)
			if len(talk.sentBuf) > talkSentBufMax {
				oldest := talk.sentOrder[0]
				talk.sentOrder = talk.sentOrder[1:]
				delete(talk.sentBuf, oldest)
			}
			talk.frag++
			s.stTalkSent.Add(1)

			talk.nextSend = talk.nextSend.Add(talkFramePeriod)
			if t.Sub(talk.nextSend) > 8*talkFramePeriod {
				talk.nextSend = t.Add(talkFramePeriod)
			}
		}
	}

	processPacket := func(raw []byte, dec []byte, fromAddr *net.UDPAddr, rebuilt bool, t time.Time) {
		if raw != nil {
			if len(raw) < 30 {
				if IsKeepaliveProbe(raw) {
					reply, fp := BuildKeepaliveReply(raw)
					s.sessionFP = &fp
					if fromAddr != nil {
						if _, err := s.conn.WriteToUDP(reply, fromAddr); err != nil {
							s.stTxErr.Add(1)
						}
					} else {
						s.writeCam(reply)
					}
				}
				return
			}
			dec = InvTranscode(raw)
		}
		if len(dec) < 40 {
			return
		}

		// Handle talkback channel (ch 1) control/login/SACK packets.
		ch := dec[14]
		sub := dec[28]
		if ch == talkChannel {
			if sub == 0x00 && len(dec) >= 300 {
				if talk.active && !talk.grantSent {
					grant := BuildTalkGrant(s.r, talkChannel, s.seq, dec, s.camGrantCap, s.mid)
					s.writeCam(grant)
					s.seq++
					talk.grantSent = true
					s.log.Info("talkback grant sent")
				}
			} else if talk.grantSent && (sub == 0x09 || sub == 0x0a) {
				talk.camReact++
				if sub == 0x09 && len(dec) >= 52 {
					cnt := int(binary.LittleEndian.Uint16(dec[42:44]))
					C := binary.LittleEndian.Uint16(dec[36:38])
					if cnt > 0 && cnt < 256 && C != 0xFFFF {
						maxK := (len(dec) - 50) / 2
						if cnt < maxK {
							maxK = cnt
						}
						for k := 0; k < maxK; k++ {
							rel := binary.LittleEndian.Uint16(dec[50+2*k : 52+2*k])
							fragU16 := C + rel
							lifted := UnwrapIndexBack(fragU16, talk.frag)
							if au, ok := talk.sentBuf[lifted]; ok {
								pkt := BuildTalkAudio(s.r, talkChannel, s.seq, talk.relseq, fragU16, fragU16, au, s.mid)
								s.writeCam(pkt)
								s.seq++
								talk.relseq++
								s.stTalkResends.Add(1)
							}
						}
					}
				}
			}
			return
		}

		// Normalize 8-byte AV header extension if present.
		if len(dec) >= 76 && sub == 0x0c && (dec[29]&0x08) != 0 {
			s.stAVExt.Add(1)
			if norm, camClk, stripped := StripAVExt(dec); stripped {
				s.camClock = camClk
				s.camClockTS = t
				s.camClockValid = true
				dec = norm
			}
		}

		// Feed Reed-Solomon FEC parity tracker on original wire frames.
		if !rebuilt && dec[28] == 0x0c && len(dec) >= 68 {
			prevP, prevR, prevB := s.fec.ParitySeen, s.fec.Recovered, s.fec.Bad
			if rebuiltFrame := s.fec.Note(dec); rebuiltFrame != nil {
				fecQueue = append(fecQueue, rebuiltFrame)
			}
			if s.fec.ParitySeen != prevP {
				s.stFECParity.Store(s.fec.ParitySeen)
			}
			if s.fec.Recovered != prevR {
				s.stFECRecovered.Store(s.fec.Recovered)
			}
			if s.fec.Bad != prevB {
				s.stFECBad.Store(s.fec.Bad)
			}
		}

		if dec[28] != 0x0c || len(dec) < 68 {
			if dec[28] == 0x0a && len(dec) >= 38 {
				s.camClock = binary.LittleEndian.Uint16(dec[36:38])
				s.camClockTS = t
				s.camClockValid = true
			}
			maybeAck(t)
			return
		}

		s.noteCamData(dec, rebuilt, t)
		maybeAck(t)
		if isIOFrame(dec) {
			return
		}

		rawIdx := binary.LittleEndian.Uint16(dec[56:58])
		idx := UnwrapIndex(rawIdx, doneUpto)
		frag := binary.LittleEndian.Uint16(dec[46:48])
		lastAVRx = t

		avlen := int(binary.LittleEndian.Uint16(dec[52:54]))
		if avlen > 1024 || 64+avlen > len(dec) {
			return
		}
		chunk := make([]byte, avlen)
		copy(chunk, dec[64:64+avlen])

		if !gmaxValid {
			if !isAVMarker(chunk) {
				return
			}
			gmax = frag
			gmaxValid = true
			if !(idx > doneUpto && idx <= doneUpto+256) {
				doneUpto = int64(rawIdx) - 1
				idx = UnwrapIndex(rawIdx, doneUpto)
			}
		} else {
			fwd := frag - gmax
			back := gmax - frag
			if fwd <= 256 {
				gmax = frag
				oobRun = 0
			} else if back <= 128 {
				// In-window retransmit filling a gap.
			} else {
				// Outage resync if stream jumped ahead >256 fragments.
				if fwd < 0x8000 {
					if frag == oobPrev+1 {
						oobRun++
					} else {
						oobRun = 1
					}
					oobPrev = frag
					if oobRun >= resyncRun {
						s.stResyncs.Add(1)
						s.log.Warn("AV stream jumped ahead after outage; re-anchoring", "fwd", fwd, "run", oobRun)
						gmaxValid = false
						oobRun = 0
						clear(msgs)
						clear(kfIdxs)
						s.fec.Reset()
						s.resetFragState()
					}
				}
				return
			}
		}

		if idx > doneUpto && idx <= doneUpto+256 {
			fm, ok := msgs[idx]
			if !ok {
				fm = make(map[uint16][]byte, 8)
				msgs[idx] = fm
			}
			fm[frag] = chunk
			if _, isKF := kfIdxs[idx]; !isKF && isKFMarker(chunk) {
				kfIdxs[idx] = struct{}{}
			}
		}

		if len(msgs) == 0 {
			return
		}
		var hi int64 = -1
		for k := range msgs {
			if k > hi {
				hi = k
			}
		}
		grace := curGrace()
		s.holdingKF = false

		// In-order NODROP sealing with emit-on-complete.
		for {
			m := doneUpto + 1
			fm, present := msgs[m]
			_, isKF := kfIdxs[m]

			var eff int
			if isKF {
				eff = kfHold
			} else if present {
				eff = grace
				if recoveryHold > eff {
					eff = recoveryHold
				}
			} else {
				eff = grace
				if nodropGrace > eff {
					eff = nodropGrace
				}
			}

			// Emit immediately if m is complete, marker-led, and bounded by m+1's first frag.
			if present {
				if nextFM, hasNext := msgs[m+1]; hasNext {
					a := sortFragsModular(fm)
					b := sortFragsModular(nextFM)
					if len(a) > 0 && len(b) > 0 && fragSpan(a) == len(a) && uint16(a[len(a)-1]+1) == b[0] && isAVMarker(fm[a[0]]) {
						delete(msgs, m)
						delete(kfIdxs, m)
						sealOne(m, fm, t)
						doneUpto = m
						continue
					}
				}
			}

			if m > hi-int64(eff) {
				if isKF && present {
					s.holdingKF = true
				}
				break
			}
			if present {
				delete(msgs, m)
				sealOne(m, fm, t)
			}
			doneUpto = m
			delete(kfIdxs, m)
		}
	}

	buf := make([]byte, 8192)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		now = time.Now()
		drainTalkCommands(now)
		maybeAck(now)
		maybeNak(now)
		pumpTalk(now)

		// Check silence / output stall gates.
		if emittedAny && s.cfg.OutputStallTimeout > 0 && now.Sub(lastAU) >= s.cfg.OutputStallTimeout {
			return fmt.Errorf("output stall: no access unit emitted for %s", now.Sub(lastAU).Round(time.Millisecond))
		}
		if s.cfg.StallTimeout > 0 {
			started := !lastAVRx.IsZero() && !lastAVRx.Before(tStreamStart)
			limit := s.cfg.FirstAUTimeout
			lastAct := lastAU
			if started {
				limit = s.cfg.StallTimeout
				if lastAVRx.After(lastAct) {
					lastAct = lastAVRx
				}
			}
			if now.Sub(lastAct) >= limit {
				return fmt.Errorf("camera stream stalled (silent for %s)", now.Sub(lastAct).Round(time.Millisecond))
			}
		}

		// Compute next wake deadline (tighter when talkback is actively pumping at 64ms).
		waitUntil := now.Add(20 * time.Millisecond)
		if talk.active && !talk.nextSend.IsZero() && talk.nextSend.Before(waitUntil) {
			waitUntil = talk.nextSend
		}
		_ = s.conn.SetReadDeadline(waitUntil)

		n, addr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.stTxErr.Add(1)
			time.Sleep(20 * time.Millisecond)
			continue
		}

		rxTime := time.Now()
		processPacket(buf[:n], nil, addr, false, rxTime)
		for len(fecQueue) > 0 {
			rebuilt := fecQueue[0]
			fecQueue = fecQueue[1:]
			processPacket(nil, rebuilt, nil, true, rxTime)
		}
	}
}
