package timeline

import (
	"math"
	"sort"
	"time"
)

const (
	ClockHZ            = 90000
	AACSamplesPerFrame = 1024
	AudioResyncMS      = 250.0
	RebaseToleranceMS  = 2000.0
)

// Timing holds the computed presentation timestamp for one video or audio AU.
type Timing struct {
	PTSMS        float64
	PTS90k       int64
	Keyframe     bool
	Interpolated bool
}

// PTSClock turns per-AU camera timestamps into a strict monotonic relative timeline.
type PTSClock struct {
	hasBase     bool
	baseMS      int64
	hasLastPTS  bool
	lastPTSMS   float64
	nominalSeed float64
	minDeltaMS  float64
	maxDeltaMS  float64
	deltas      []float64
	maxWindow   int
	hasPrevTS   bool
	prevValidTS int64
	hasPrevFNo  bool
	prevFrameNo uint32

	N           uint64
	NInterp     uint64
	NClamp      uint64
	NKFMismatch uint64
}

// NewPTSClock creates a PTSClock with sensible defaults for video (77ms) or audio (64ms).
func NewPTSClock(nominalMS float64) *PTSClock {
	return &PTSClock{
		nominalSeed: nominalMS,
		minDeltaMS:  1.0,
		maxDeltaMS:  1000.0,
		maxWindow:   64,
	}
}

func (c *PTSClock) SetBase(baseMS int64) {
	if !c.hasBase {
		c.baseMS = baseMS
		c.hasBase = true
	}
}

func (c *PTSClock) ShiftBase(deltaMS int64) {
	if c.hasBase {
		c.baseMS += deltaMS
	}
}

func (c *PTSClock) NominalMS() float64 {
	if len(c.deltas) == 0 {
		return c.nominalSeed
	}
	cp := make([]float64, len(c.deltas))
	copy(cp, c.deltas)
	sort.Float64s(cp)
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return 0.5 * (cp[n/2-1] + cp[n/2])
}

// Feed assigns a strictly monotonic relative PTS to one AU.
func (c *PTSClock) Feed(timestampMS *float64, tsValid bool, isKeyframe bool, frameNo *uint32, nalKeyframe *bool) Timing {
	c.N++
	valid := tsValid && timestampMS != nil

	var raw float64
	if valid {
		ts := *timestampMS
		if !c.hasBase {
			c.baseMS = int64(math.Round(ts))
			c.hasBase = true
		}
		raw = ts - float64(c.baseMS)
		tsInt := int64(math.Round(ts))
		if c.hasPrevTS {
			d := float64(tsInt - c.prevValidTS)
			if frameNo != nil && c.hasPrevFNo && *frameNo > c.prevFrameNo {
				fg := *frameNo - c.prevFrameNo
				if fg >= 1 && fg <= 8 && d > 0 {
					d = d / float64(fg)
				}
			}
			if d > 0 && d < c.maxDeltaMS {
				if len(c.deltas) >= c.maxWindow {
					c.deltas = c.deltas[1:]
				}
				c.deltas = append(c.deltas, d)
			}
		}
		c.prevValidTS = tsInt
		c.hasPrevTS = true
		if frameNo != nil {
			c.prevFrameNo = *frameNo
			c.hasPrevFNo = true
		}
	} else {
		c.NInterp++
		step := c.NominalMS()
		if frameNo != nil && c.hasPrevFNo && *frameNo > c.prevFrameNo {
			fg := *frameNo - c.prevFrameNo
			if fg >= 1 && fg <= 8 {
				step = c.NominalMS() * float64(fg)
				c.prevFrameNo = *frameNo
			}
		}
		basePTS := 0.0
		if c.hasLastPTS {
			basePTS = c.lastPTSMS
		}
		raw = basePTS + step
	}

	if !c.hasBase && !c.hasLastPTS {
		raw = 0.0
	}

	var ptsMS float64
	if !c.hasLastPTS {
		ptsMS = math.Max(0.0, raw)
	} else if raw < c.lastPTSMS+c.minDeltaMS {
		ptsMS = c.lastPTSMS + c.minDeltaMS
		c.NClamp++
	} else {
		ptsMS = raw
	}
	c.lastPTSMS = ptsMS
	c.hasLastPTS = true

	if nalKeyframe != nil && *nalKeyframe != isKeyframe {
		c.NKFMismatch++
	}

	pts90k := int64(math.Round(ptsMS * 90.0))
	return Timing{
		PTSMS:        ptsMS,
		PTS90k:       pts90k,
		Keyframe:     isKeyframe,
		Interpolated: !valid,
	}
}

// AudioTimeline produces smooth, even 64ms AAC-LC steps checked against camera ts_sec
// on every second boundary (port of niruse/cuboai #141 fix — eliminates iOS/HomeKit dropouts).
type AudioTimeline struct {
	spf      int
	frameMS  float64
	hasSec   bool
	curSec   uint32
	hasNext  bool
	nextMS   float64
	locked   bool
	started  bool
	NResync  uint64
}

func NewAudioTimeline(sampleRate int) *AudioTimeline {
	if sampleRate <= 0 {
		sampleRate = 16000
	}
	return &AudioTimeline{
		spf:     AACSamplesPerFrame,
		frameMS: 1000.0 * float64(AACSamplesPerFrame) / float64(sampleRate),
	}
}

func (a *AudioTimeline) TimestampMS(tsSec uint32, sampleRate int) float64 {
	if sampleRate > 0 {
		a.frameMS = 1000.0 * float64(a.spf) / float64(sampleRate)
	}
	secMS := float64(tsSec) * 1000.0
	if !a.hasNext {
		a.nextMS = secMS
		a.hasNext = true
	} else if !a.hasSec || tsSec != a.curSec {
		errMS := a.nextMS - secMS
		slack := a.frameMS
		if a.locked {
			slack = AudioResyncMS
		}
		if errMS >= -slack && errMS <= a.frameMS+slack {
			a.locked = true
		} else {
			a.nextMS = secMS
			if a.started {
				a.NResync++
			}
			a.locked = false
		}
		a.started = true
	}
	a.curSec = tsSec
	a.hasSec = true
	ms := a.nextMS
	a.nextMS += a.frameMS
	return ms
}

func (a *AudioTimeline) Skip() {
	if a.hasNext {
		a.nextMS += a.frameMS
	}
}

// AVTimeline maintains a shared epoch for video and audio so A/V stay lip-synced
// across loss and camera reconnects/reboots.
type AVTimeline struct {
	v        *PTSClock
	a        *PTSClock
	atl      *AudioTimeline
	hasBase  bool
	baseMS   int64
	baseWall time.Time
	lastWall time.Time
	disc     bool
	clock    func() time.Time

	NRebase uint64
}

func NewAVTimeline() *AVTimeline {
	return &AVTimeline{
		v:     NewPTSClock(77.0),
		a:     NewPTSClock(64.0),
		atl:   NewAudioTimeline(16000),
		clock: time.Now,
	}
}

func (av *AVTimeline) ensureBase(tsMS int64) {
	if !av.hasBase {
		av.baseMS = tsMS
		av.hasBase = true
		av.baseWall = av.clock()
		av.v.SetBase(tsMS)
		av.a.SetBase(tsMS)
	}
}

// BaseWallTime returns the wall-clock origin corresponding to PTS=0 (for RTCP NTP).
func (av *AVTimeline) BaseWallTime() time.Time {
	if av.baseWall.IsZero() {
		return av.clock()
	}
	return av.baseWall
}

// MarkDiscontinuity should be called after a camera session reconnect so any camera
// reboot or NTP clock step rebases both video and audio together.
func (av *AVTimeline) MarkDiscontinuity() {
	av.disc = true
}

func (av *AVTimeline) maybeRebase(tsMS int64) {
	if !av.disc {
		return
	}
	av.disc = false
	if !av.hasBase || !av.v.hasLastPTS || av.lastWall.IsZero() {
		return
	}
	raw := float64(tsMS - av.baseMS)
	expected := av.v.lastPTSMS + av.clock().Sub(av.lastWall).Seconds()*1000.0
	delta := raw - expected
	if math.Abs(delta) > RebaseToleranceMS {
		d := int64(math.Round(delta))
		av.baseMS += d
		av.v.ShiftBase(d)
		av.a.ShiftBase(d)
		av.NRebase++
	}
}

// Video assigns a presentation timestamp to a video AU.
func (av *AVTimeline) Video(timestampMS *int64, tsValid bool, isKeyframe bool, frameNo *uint32, nalKeyframe *bool) Timing {
	var t Timing
	if timestampMS != nil {
		if tsValid {
			av.ensureBase(*timestampMS)
			av.maybeRebase(*timestampMS)
		}
		f := float64(*timestampMS)
		t = av.v.Feed(&f, tsValid, isKeyframe, frameNo, nalKeyframe)
	} else {
		kf := isKeyframe
		if nalKeyframe != nil {
			kf = *nalKeyframe
		}
		t = av.v.Feed(nil, false, kf, frameNo, nalKeyframe)
	}
	av.lastWall = av.clock()
	return t
}

// Audio assigns a presentation timestamp to an audio AU on the shared epoch.
func (av *AVTimeline) Audio(tsSec *uint32, tsValid bool, sampleRate int) Timing {
	if tsSec != nil && tsValid {
		av.ensureBase(int64(*tsSec) * 1000)
		ms := av.atl.TimestampMS(*tsSec, sampleRate)
		return av.a.Feed(&ms, true, true, nil, nil)
	}
	av.atl.Skip()
	return av.a.Feed(nil, false, true, nil, nil)
}
