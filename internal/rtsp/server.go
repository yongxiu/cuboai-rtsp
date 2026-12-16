package rtsp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v4"
	"github.com/bluenviron/gortsplib/v4/pkg/base"
	"github.com/bluenviron/gortsplib/v4/pkg/description"
	"github.com/bluenviron/gortsplib/v4/pkg/format"
	"github.com/bluenviron/gortsplib/v4/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v4/pkg/format/rtph265"
	"github.com/bluenviron/gortsplib/v4/pkg/format/rtpmpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/pion/rtp"

	"github.com/cuboai-rtsp/cuboai-rtsp/internal/timeline"
	"github.com/cuboai-rtsp/cuboai-rtsp/internal/tutk"
)

// CameraConfig describes one CuboAI camera exposed on an RTSP path.
type CameraConfig struct {
	Name               string
	UID                string
	Account            string
	Password           string
	CameraIP           string
	AlwaysOn           bool
	IdleTimeout        time.Duration
	CleanGOP           bool
	EnableAudio        bool
	EnableBackchannel  bool
	StallTimeout       time.Duration
	OutputStallTimeout time.Duration
	FirstAUTimeout     time.Duration
	DesyncReconnect    time.Duration
}

// ServerConfig configures the RTSP server.
type ServerConfig struct {
	RTSPAddress     string
	UDPRTPAddress   string
	UDPRTCPAddress  string
	Username        string
	Password        string
	Verbose         bool
	VerboseInterval time.Duration
	Cameras         []CameraConfig
	Logger          *slog.Logger
}

// Server exposes one or more CuboAI cameras directly over RTSP (zero transcoding).
type Server struct {
	cfg    ServerConfig
	log    *slog.Logger
	rtsp   *gortsplib.Server
	cams   map[string]*cameraStream
	sessMu sync.Mutex
	sess   map[*gortsplib.ServerSession]*sessionState

	rootCtx    context.Context
	rootCancel context.CancelFunc
	wg         sync.WaitGroup
}

type sessionState struct {
	cam         *cameraStream
	talkActive  bool
	backDecoder *rtpmpeg4audio.Decoder
}

type cameraStream struct {
	cfg    CameraConfig
	path   string
	server *Server
	log    *slog.Logger

	mu           sync.Mutex
	running      bool
	cancel       context.CancelFunc
	stream       *gortsplib.ServerStream
	readyCh      chan struct{}
	readyErr     error
	viewers      int
	idleTimer    *time.Timer
	activeSess   *tutk.Session
	videoCodec   tutk.VideoCodec
	videoMedia   *description.Media
	audioMedia   *description.Media
	backMedia    *description.Media
	h264Fmt      *format.H264
	h265Fmt      *format.H265
	aacFmt       *format.MPEG4Audio
	backFmt      *format.MPEG4Audio
	h264Enc      *rtph264.Encoder
	h265Enc      *rtph265.Encoder
	aacEnc       *rtpmpeg4audio.Encoder
	videoRTPBase uint32
	audioRTPBase uint32
}

func randUint32() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}

func normalizePath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimLeft(p, "/")
	if p == "" {
		return "/cubo"
	}
	return "/" + p
}

// NewServer constructs an RTSP server for the configured CuboAI cameras.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.RTSPAddress == "" {
		cfg.RTSPAddress = ":8554"
	}
	if cfg.VerboseInterval <= 0 {
		cfg.VerboseInterval = 10 * time.Second
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if len(cfg.Cameras) == 0 {
		return nil, fmt.Errorf("at least one camera must be configured")
	}

	s := &Server{
		cfg:  cfg,
		log:  logger,
		cams: make(map[string]*cameraStream, len(cfg.Cameras)),
		sess: make(map[*gortsplib.ServerSession]*sessionState),
	}

	for _, cc := range cfg.Cameras {
		if cc.IdleTimeout <= 0 {
			cc.IdleTimeout = 15 * time.Second
		}
		if cc.StallTimeout <= 0 {
			cc.StallTimeout = 6 * time.Second
		}
		if cc.OutputStallTimeout <= 0 {
			cc.OutputStallTimeout = 10 * time.Second
		}
		if cc.FirstAUTimeout <= 0 {
			cc.FirstAUTimeout = 15 * time.Second
		}
		if cc.DesyncReconnect <= 0 {
			cc.DesyncReconnect = 10 * time.Second
		}
		path := normalizePath(cc.Name)
		if _, dup := s.cams[path]; dup {
			return nil, fmt.Errorf("duplicate camera RTSP path %q", path)
		}
		s.cams[path] = &cameraStream{
			cfg:    cc,
			path:   path,
			server: s,
			log:    logger.With("camera", path),
		}
	}

	s.rtsp = &gortsplib.Server{
		Handler:        s,
		RTSPAddress:    cfg.RTSPAddress,
		UDPRTPAddress:  cfg.UDPRTPAddress,
		UDPRTCPAddress: cfg.UDPRTCPAddress,
	}
	return s, nil
}

// Run starts the RTSP listener and blocks until ctx is canceled or a fatal server error occurs.
func (s *Server) Run(ctx context.Context) error {
	s.rootCtx, s.rootCancel = context.WithCancel(ctx)
	defer s.rootCancel()

	if err := s.rtsp.Start(); err != nil {
		return fmt.Errorf("start RTSP server on %s: %w", s.cfg.RTSPAddress, err)
	}
	defer func() {
		for _, cam := range s.cams {
			cam.stop()
		}
		s.rtsp.Close()
		s.wg.Wait()
	}()

	for _, cam := range s.cams {
		s.log.Info("RTSP stream ready",
			"url", fmt.Sprintf("rtsp://<host>%s%s", s.cfg.RTSPAddress, cam.path),
			"camera_ip", cam.cfg.CameraIP,
			"always_on", cam.cfg.AlwaysOn,
			"audio", cam.cfg.EnableAudio,
			"backchannel", cam.cfg.EnableBackchannel,
		)
		if cam.cfg.AlwaysOn {
			cam.ensureStarted()
		}
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.rtsp.Wait()
	}()

	select {
	case <-ctx.Done():
		s.log.Info("shutting down RTSP server")
		return nil
	case err := <-errCh:
		return err
	}
}

func (s *Server) checkAuth(req *base.Request) *base.Response {
	if s.cfg.Username == "" && s.cfg.Password == "" {
		return nil
	}
	authHdr := req.Header["Authorization"]
	if len(authHdr) > 0 && strings.HasPrefix(authHdr[0], "Basic ") {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(authHdr[0], "Basic "))
		if err == nil {
			parts := strings.SplitN(string(raw), ":", 2)
			if len(parts) == 2 &&
				subtle.ConstantTimeCompare([]byte(parts[0]), []byte(s.cfg.Username)) == 1 &&
				subtle.ConstantTimeCompare([]byte(parts[1]), []byte(s.cfg.Password)) == 1 {
				return nil
			}
		}
	}
	return &base.Response{
		StatusCode: base.StatusUnauthorized,
		Header: base.Header{
			"WWW-Authenticate": base.HeaderValue{`Basic realm="cuboai-rtsp"`},
		},
	}
}

func (s *Server) lookupCam(path string) *cameraStream {
	p := normalizePath(path)
	if cam, ok := s.cams[p]; ok {
		return cam
	}
	// If only one camera is configured, allow root "/" as a convenience alias.
	if len(s.cams) == 1 && (path == "" || path == "/") {
		for _, cam := range s.cams {
			return cam
		}
	}
	return nil
}

// OnConnOpen implements gortsplib.ServerHandlerOnConnOpen.
func (s *Server) OnConnOpen(ctx *gortsplib.ServerHandlerOnConnOpenCtx) {
	s.log.Debug("RTSP conn opened", "remote", ctx.Conn.NetConn().RemoteAddr())
}

// OnConnClose implements gortsplib.ServerHandlerOnConnClose.
func (s *Server) OnConnClose(ctx *gortsplib.ServerHandlerOnConnCloseCtx) {
	s.log.Debug("RTSP conn closed", "remote", ctx.Conn.NetConn().RemoteAddr(), "err", ctx.Error)
}

// OnSessionOpen implements gortsplib.ServerHandlerOnSessionOpen.
func (s *Server) OnSessionOpen(ctx *gortsplib.ServerHandlerOnSessionOpenCtx) {
	s.sessMu.Lock()
	s.sess[ctx.Session] = &sessionState{}
	s.sessMu.Unlock()
}

// OnSessionClose implements gortsplib.ServerHandlerOnSessionClose.
func (s *Server) OnSessionClose(ctx *gortsplib.ServerHandlerOnSessionCloseCtx) {
	s.sessMu.Lock()
	st := s.sess[ctx.Session]
	delete(s.sess, ctx.Session)
	s.sessMu.Unlock()

	if st != nil && st.cam != nil {
		if st.talkActive {
			st.cam.stopTalk()
		}
		st.cam.removeViewer()
		s.log.Info("RTSP client disconnected", "path", st.cam.path, "err", ctx.Error)
	}
}

// OnDescribe implements gortsplib.ServerHandlerOnDescribe.
func (s *Server) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if resp := s.checkAuth(ctx.Request); resp != nil {
		return resp, nil, nil
	}
	cam := s.lookupCam(ctx.Path)
	if cam == nil {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	st, err := cam.waitReady(15 * time.Second)
	if err != nil {
		cam.log.Warn("DESCRIBE failed waiting for camera stream", "err", err)
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, st, nil
}

// OnSetup implements gortsplib.ServerHandlerOnSetup.
func (s *Server) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if resp := s.checkAuth(ctx.Request); resp != nil {
		return resp, nil, nil
	}
	cam := s.lookupCam(ctx.Path)
	if cam == nil {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	st, err := cam.waitReady(15 * time.Second)
	if err != nil {
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}

	s.sessMu.Lock()
	ss := s.sess[ctx.Session]
	if ss != nil && ss.cam == nil {
		ss.cam = cam
		cam.addViewer()
	}
	s.sessMu.Unlock()

	return &base.Response{StatusCode: base.StatusOK}, st, nil
}

// OnPlay implements gortsplib.ServerHandlerOnPlay.
func (s *Server) OnPlay(ctx *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	s.sessMu.Lock()
	ss := s.sess[ctx.Session]
	s.sessMu.Unlock()

	if ss != nil && ss.cam != nil {
		cam := ss.cam
		cam.log.Info("RTSP client playing", "path", cam.path)

		// Wire ONVIF backchannel RTP packets (only fires for clients that SETUP the backchannel track).
		if cam.cfg.EnableBackchannel {
			ctx.Session.OnPacketRTPAny(func(m *description.Media, f format.Format, pkt *rtp.Packet) {
				if !m.IsBackChannel {
					return
				}
				mf, ok := f.(*format.MPEG4Audio)
				if !ok {
					return
				}
				if ss.backDecoder == nil {
					dec, err := mf.CreateDecoder()
					if err != nil {
						cam.log.Warn("failed to create backchannel AAC decoder", "err", err)
						return
					}
					ss.backDecoder = dec
				}
				aus, err := ss.backDecoder.Decode(pkt)
				if err != nil || len(aus) == 0 {
					return
				}
				ss.talkActive = true
				sr := 16000
				ch := 1
				if mf.Config != nil {
					if mf.Config.SampleRate > 0 {
						sr = mf.Config.SampleRate
					}
					if mf.Config.ChannelCount > 0 {
						ch = mf.Config.ChannelCount
					}
				}
				for _, rawAU := range aus {
					adts, werr := tutk.WrapADTS(rawAU, sr, ch)
					if werr != nil {
						continue
					}
					cam.pushTalkADTS(adts)
				}
			})
		}
	}

	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (c *cameraStream) addViewer() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.viewers++
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
}

func (c *cameraStream) removeViewer() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.viewers > 0 {
		c.viewers--
	}
	if c.viewers == 0 && !c.cfg.AlwaysOn && c.running {
		if c.idleTimer != nil {
			c.idleTimer.Stop()
		}
		timeout := c.cfg.IdleTimeout
		c.idleTimer = time.AfterFunc(timeout, func() {
			c.mu.Lock()
			stillIdle := c.viewers == 0 && !c.cfg.AlwaysOn
			c.mu.Unlock()
			if stillIdle {
				c.log.Info("no active RTSP viewers after idle grace; disconnecting camera", "idle", timeout)
				c.stop()
			}
		})
	}
}

func (c *cameraStream) pushTalkADTS(adts []byte) {
	c.mu.Lock()
	sess := c.activeSess
	c.mu.Unlock()
	if sess != nil {
		sess.PushTalkADTS(adts)
	}
}

func (c *cameraStream) stopTalk() {
	c.mu.Lock()
	sess := c.activeSess
	c.mu.Unlock()
	if sess != nil {
		sess.StopTalk()
	}
}

func (c *cameraStream) ensureStarted() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
	if c.running {
		return c.readyCh
	}
	ctx, cancel := context.WithCancel(c.server.rootCtx)
	c.running = true
	c.cancel = cancel
	c.readyCh = make(chan struct{})
	c.readyErr = nil
	readyCh := c.readyCh

	c.server.wg.Add(1)
	go func() {
		defer c.server.wg.Done()
		c.runLoop(ctx)
	}()

	// Arm an initial idle timer in on-demand mode so a DESCRIBE-only probe
	// that never proceeds to SETUP still cleans up the camera session.
	if !c.cfg.AlwaysOn && c.viewers == 0 {
		timeout := c.cfg.IdleTimeout
		if timeout < 20*time.Second {
			timeout = 20 * time.Second
		}
		c.idleTimer = time.AfterFunc(timeout, func() {
			c.mu.Lock()
			stillIdle := c.viewers == 0 && !c.cfg.AlwaysOn
			c.mu.Unlock()
			if stillIdle {
				c.log.Info("no RTSP SETUP received after DESCRIBE; disconnecting camera", "idle", timeout)
				c.stop()
			}
		})
	}
	return readyCh
}

func (c *cameraStream) waitReady(timeout time.Duration) (*gortsplib.ServerStream, error) {
	readyCh := c.ensureStarted()

	c.mu.Lock()
	if c.stream != nil {
		st := c.stream
		c.mu.Unlock()
		return st, nil
	}
	c.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-readyCh:
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.stream == nil {
			if c.readyErr != nil {
				return nil, c.readyErr
			}
			return nil, fmt.Errorf("camera stream stopped before becoming ready")
		}
		return c.stream, nil
	case <-timer.C:
		return nil, fmt.Errorf("timed out after %s waiting for initial keyframe from camera", timeout)
	case <-c.server.rootCtx.Done():
		return nil, c.server.rootCtx.Err()
	}
}

func (c *cameraStream) stop() {
	c.mu.Lock()
	cancel := c.cancel
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (c *cameraStream) initServerStream(codec tutk.VideoCodec, nalus [][]byte) error {
	var medias []*description.Media

	switch codec {
	case tutk.CodecH264:
		sps, pps := tutk.ExtractH264Params(nalus)
		h264Fmt := &format.H264{
			PayloadTyp:        96,
			PacketizationMode: 1,
			SPS:               sps,
			PPS:               pps,
		}
		enc, err := h264Fmt.CreateEncoder()
		if err != nil {
			return fmt.Errorf("create H264 RTP encoder: %w", err)
		}
		vm := &description.Media{
			Type:    description.MediaTypeVideo,
			Formats: []format.Format{h264Fmt},
		}
		c.h264Fmt = h264Fmt
		c.h264Enc = enc
		c.videoMedia = vm
		medias = append(medias, vm)

	case tutk.CodecHEVC:
		vps, sps, pps := tutk.ExtractH265Params(nalus)
		h265Fmt := &format.H265{
			PayloadTyp: 96,
			VPS:        vps,
			SPS:        sps,
			PPS:        pps,
		}
		enc, err := h265Fmt.CreateEncoder()
		if err != nil {
			return fmt.Errorf("create H265 RTP encoder: %w", err)
		}
		vm := &description.Media{
			Type:    description.MediaTypeVideo,
			Formats: []format.Format{h265Fmt},
		}
		c.h265Fmt = h265Fmt
		c.h265Enc = enc
		c.videoMedia = vm
		medias = append(medias, vm)

	default:
		return fmt.Errorf("unsupported video codec %q", codec)
	}

	if c.cfg.EnableAudio {
		aacFmt := &format.MPEG4Audio{
			PayloadTyp:     97,
			ProfileLevelID: 1,
			Config: &mpeg4audio.AudioSpecificConfig{
				Type:         mpeg4audio.ObjectTypeAACLC,
				SampleRate:   16000,
				ChannelCount: 1,
			},
			SizeLength:       13,
			IndexLength:      3,
			IndexDeltaLength: 3,
		}
		enc, err := aacFmt.CreateEncoder()
		if err != nil {
			return fmt.Errorf("create AAC RTP encoder: %w", err)
		}
		am := &description.Media{
			Type:    description.MediaTypeAudio,
			Formats: []format.Format{aacFmt},
		}
		c.aacFmt = aacFmt
		c.aacEnc = enc
		c.audioMedia = am
		medias = append(medias, am)
	}

	if c.cfg.EnableBackchannel {
		backFmt := &format.MPEG4Audio{
			PayloadTyp:     98,
			ProfileLevelID: 1,
			Config: &mpeg4audio.AudioSpecificConfig{
				Type:         mpeg4audio.ObjectTypeAACLC,
				SampleRate:   16000,
				ChannelCount: 1,
			},
			SizeLength:       13,
			IndexLength:      3,
			IndexDeltaLength: 3,
		}
		bm := &description.Media{
			Type:          description.MediaTypeAudio,
			IsBackChannel: true,
			Formats:       []format.Format{backFmt},
		}
		c.backFmt = backFmt
		c.backMedia = bm
		medias = append(medias, bm)
	}

	st := &gortsplib.ServerStream{
		Server: c.server.rtsp,
		Desc:   &description.Session{Medias: medias},
	}
	if err := st.Initialize(); err != nil {
		return fmt.Errorf("initialize RTSP ServerStream: %w", err)
	}

	c.videoCodec = codec
	c.videoRTPBase = randUint32()
	c.audioRTPBase = randUint32()
	c.stream = st
	c.log.Info("RTSP tracks initialized",
		"video_codec", string(codec),
		"audio", c.cfg.EnableAudio,
		"backchannel", c.cfg.EnableBackchannel,
	)
	return nil
}

func (c *cameraStream) runLoop(ctx context.Context) {
	defer func() {
		c.mu.Lock()
		c.running = false
		c.cancel = nil
		c.activeSess = nil
		if c.stream != nil {
			c.stream.Close()
			c.stream = nil
		}
		select {
		case <-c.readyCh:
		default:
			close(c.readyCh)
		}
		c.mu.Unlock()
	}()

	avt := timeline.NewAVTimeline()
	backoffs := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
	failCount := 0
	connectedOnce := false

	for ctx.Err() == nil {
		sess := tutk.NewSession(tutk.SessionConfig{
			UID:                c.cfg.UID,
			Account:            c.cfg.Account,
			Password:           c.cfg.Password,
			CameraIP:           c.cfg.CameraIP,
			StallTimeout:       c.cfg.StallTimeout,
			OutputStallTimeout: c.cfg.OutputStallTimeout,
			FirstAUTimeout:     c.cfg.FirstAUTimeout,
			Logger:             c.log,
		})

		if err := sess.Connect(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			c.log.Warn("camera connect failed", "err", err)
			failCount++
			// If first connect fails repeatedly with no stream yet, surface error to waiting DESCRIBE.
			if !connectedOnce && failCount >= 3 {
				c.mu.Lock()
				c.readyErr = err
				select {
				case <-c.readyCh:
				default:
					close(c.readyCh)
				}
				c.mu.Unlock()
				if !c.cfg.AlwaysOn {
					return
				}
			}
			bo := backoffs[min(failCount-1, len(backoffs)-1)]
			select {
			case <-ctx.Done():
				return
			case <-time.After(bo):
			}
			continue
		}

		if connectedOnce {
			avt.MarkDiscontinuity()
		}
		connectedOnce = true
		failCount = 0

		c.mu.Lock()
		c.activeSess = sess
		c.mu.Unlock()

		sessCtx, sessCancel := context.WithCancel(ctx)
		auCh := make(chan tutk.AccessUnit, 256)
		errCh := make(chan error, 1)

		go func() {
			errCh <- sess.Stream(sessCtx, auCh)
			close(auCh)
		}()

		var statsStop chan struct{}
		if c.server.cfg.Verbose {
			statsStop = make(chan struct{})
			go c.logStatsLoop(sess, statsStop)
		}

		c.consumeAUs(sessCtx, sessCancel, auCh, avt)

		if statsStop != nil {
			close(statsStop)
		}
		sessCancel()
		streamErr := <-errCh
		sess.Disconnect()

		c.mu.Lock()
		if c.activeSess == sess {
			c.activeSess = nil
		}
		c.mu.Unlock()

		if ctx.Err() != nil {
			return
		}
		c.log.Warn("camera session ended; reconnecting", "err", streamErr)
		select {
		case <-ctx.Done():
			return
		case <-time.After(1 * time.Second):
		}
	}
}

func (c *cameraStream) consumeAUs(ctx context.Context, sessCancel context.CancelFunc, auCh <-chan tutk.AccessUnit, avt *timeline.AVTimeline) {
	synced := !c.cfg.CleanGOP
	var desyncSince time.Time
	if c.cfg.CleanGOP {
		desyncSince = time.Now()
	}
	cgDropped := 0

	desyncTicker := time.NewTicker(500 * time.Millisecond)
	defer desyncTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-desyncTicker.C:
			if c.cfg.CleanGOP && !synced && !desyncSince.IsZero() && time.Since(desyncSince) >= c.cfg.DesyncReconnect {
				c.log.Warn("no clean IDR received within desync window; forcing reconnect",
					"elapsed", time.Since(desyncSince).Round(time.Millisecond),
					"dropped_aus", cgDropped,
				)
				sessCancel()
				return
			}
		case au, ok := <-auCh:
			if !ok {
				return
			}
			if au.IsAudio {
				c.handleAudioAU(au, avt)
				continue
			}
			c.handleVideoAU(au, avt, &synced, &desyncSince, &cgDropped)
		}
	}
}

func (c *cameraStream) handleVideoAU(au tutk.AccessUnit, avt *timeline.AVTimeline, synced *bool, desyncSince *time.Time, cgDropped *int) {
	nalus := tutk.SplitAnnexB(au.Data)
	if len(nalus) == 0 {
		return
	}

	// Lazily initialize RTSP ServerStream once we know the codec + parameter sets.
	c.mu.Lock()
	streamReady := c.stream != nil
	c.mu.Unlock()

	if !streamReady {
		codec := tutk.CodecUnknown
		if au.VideoFI != nil && au.VideoFI.Codec != tutk.CodecUnknown {
			codec = au.VideoFI.Codec
		} else {
			codec = tutk.DetectVideoCodec(au.Data)
		}
		if codec == tutk.CodecUnknown {
			return // Wait for a keyframe / FRAMEINFO instead of guessing wrong.
		}
		// Wait for SPS+PPS (H.264) or VPS+SPS+PPS (HEVC) so the very first DESCRIBE has complete SDP.
		if codec == tutk.CodecH264 {
			sps, pps := tutk.ExtractH264Params(nalus)
			if len(sps) == 0 || len(pps) == 0 {
				return
			}
		} else if codec == tutk.CodecHEVC {
			vps, sps, pps := tutk.ExtractH265Params(nalus)
			if len(vps) == 0 || len(sps) == 0 || len(pps) == 0 {
				return
			}
		}

		c.mu.Lock()
		err := c.initServerStream(codec, nalus)
		if err != nil {
			c.readyErr = err
			c.log.Error("failed to initialize RTSP stream", "err", err)
		}
		select {
		case <-c.readyCh:
		default:
			close(c.readyCh)
		}
		c.mu.Unlock()
		if err != nil {
			return
		}
	}

	// Clean-GOP gating: drop incomplete AUs and poisoned GOP tails until next clean IDR.
	nalKF := tutk.IsVideoKeyframe(au.Data, c.videoCodec)
	if c.cfg.CleanGOP {
		if au.VideoFI == nil {
			if *synced {
				*synced = false
				*desyncSince = time.Now()
				c.log.Debug("clean_gop: incomplete video AU -> awaiting IDR")
			}
			*cgDropped++
			return
		}
		if !*synced {
			if au.VideoFI.IsKeyframe || nalKF {
				*synced = true
				*desyncSince = time.Time{}
				if *cgDropped > 0 {
					c.log.Debug("clean_gop: resynced at IDR", "dropped", *cgDropped)
					*cgDropped = 0
				}
			} else {
				*cgDropped++
				return
			}
		}
	}

	var tsMS *int64
	var tsValid, isKF bool
	var frameNo *uint32
	if au.VideoFI != nil {
		v := au.VideoFI.TimestampMS
		tsMS = &v
		tsValid = au.VideoFI.TSValid
		isKF = au.VideoFI.IsKeyframe
		fn := au.VideoFI.FrameNo
		frameNo = &fn
	} else {
		isKF = nalKF
	}

	timing := avt.Video(tsMS, tsValid, isKF, frameNo, &nalKF)
	ntp := avt.BaseWallTime().Add(time.Duration(timing.PTSMS * float64(time.Millisecond)))
	rtpTS := uint32(int64(c.videoRTPBase) + timing.PTS90k)

	var pkts []*rtp.Packet
	var err error
	switch c.videoCodec {
	case tutk.CodecH264:
		if sps, pps := tutk.ExtractH264Params(nalus); len(sps) > 0 && len(pps) > 0 {
			c.h264Fmt.SafeSetParams(sps, pps)
		}
		pkts, err = c.h264Enc.Encode(nalus)
	case tutk.CodecHEVC:
		if vps, sps, pps := tutk.ExtractH265Params(nalus); len(vps) > 0 && len(sps) > 0 && len(pps) > 0 {
			c.h265Fmt.SafeSetParams(vps, sps, pps)
		}
		pkts, err = c.h265Enc.Encode(nalus)
	}
	if err != nil {
		c.log.Debug("RTP video encode failed", "err", err)
		return
	}
	for _, pkt := range pkts {
		pkt.Timestamp = rtpTS
		_ = c.stream.WritePacketRTPWithNTP(c.videoMedia, pkt, ntp)
	}
}

func (c *cameraStream) handleAudioAU(au tutk.AccessUnit, avt *timeline.AVTimeline) {
	if !c.cfg.EnableAudio {
		return
	}
	c.mu.Lock()
	ready := c.stream != nil && c.audioMedia != nil && c.aacEnc != nil
	c.mu.Unlock()
	if !ready {
		return
	}

	rawAAC, ok := tutk.StripADTS(au.Data)
	if !ok {
		return
	}

	var tsSec *uint32
	tsValid := false
	sampleRate := 16000
	if au.AudioFI != nil {
		s := au.AudioFI.TSSec
		tsSec = &s
		tsValid = au.AudioFI.TSValid
		if au.AudioFI.SampleRate > 0 {
			sampleRate = int(au.AudioFI.SampleRate)
		}
	}

	timing := avt.Audio(tsSec, tsValid, sampleRate)
	ntp := avt.BaseWallTime().Add(time.Duration(timing.PTSMS * float64(time.Millisecond)))
	ptsSamples := int64(math.Round(timing.PTSMS * float64(sampleRate) / 1000.0))
	rtpTS := uint32(int64(c.audioRTPBase) + ptsSamples)

	pkts, err := c.aacEnc.Encode([][]byte{rawAAC})
	if err != nil {
		c.log.Debug("RTP audio encode failed", "err", err)
		return
	}
	for _, pkt := range pkts {
		pkt.Timestamp = rtpTS
		_ = c.stream.WritePacketRTPWithNTP(c.audioMedia, pkt, ntp)
	}
}

func (c *cameraStream) logStatsLoop(sess *tutk.Session, stop <-chan struct{}) {
	ticker := time.NewTicker(c.server.cfg.VerboseInterval)
	defer ticker.Stop()

	prev := sess.Stats()
	prevT := time.Now()
	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			cur := sess.Stats()
			dt := now.Sub(prevT).Seconds()
			if dt <= 0 {
				dt = 1
			}
			dVid := cur.AUVideo - prev.AUVideo
			dBytes := (cur.BytesVideo - prev.BytesVideo) + (cur.BytesAudio - prev.BytesAudio)
			dRecv := cur.FragsRecv - prev.FragsRecv
			dRec := cur.ResendRecovered - prev.ResendRecovered
			dHoles := cur.Holes - prev.Holes
			dFirst := uint64(0)
			if dRecv > dRec {
				dFirst = dRecv - dRec
			}
			lossPct := 0.0
			if dFirst+dHoles > 0 {
				lossPct = 100.0 * float64(dHoles) / float64(dFirst+dHoles)
			}

			c.log.Info("stream health",
				"fps", fmt.Sprintf("%.1f", float64(dVid)/dt),
				"mbps", fmt.Sprintf("%.2f", float64(dBytes)*8.0/1e6/dt),
				"loss_pct", fmt.Sprintf("%.1f%%", lossPct),
				"resend_rec", dRec,
				"fec_rec", cur.FECRecovered-prev.FECRecovered,
				"inc_au", cur.AUIncomplete-prev.AUIncomplete,
				"kf_inc", fmt.Sprintf("%d/%d", cur.KFIncomplete-prev.KFIncomplete, cur.KFTotal-prev.KFTotal),
				"talk_tx", cur.TalkFramesSent,
				"talk_retx", cur.TalkResends,
			)
			prev = cur
			prevT = now
		}
	}
}
