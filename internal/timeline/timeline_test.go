package timeline

import (
	"math"
	"testing"
	"time"
)

func TestPTSClockCadenceAndInterpolation(t *testing.T) {
	c := NewPTSClock(77.0)
	base := float64(1780922252778)
	fn := uint32(100)
	r0 := c.Feed(&base, true, true, &fn, nil)
	if r0.PTSMS != 0 || r0.PTS90k != 0 {
		t.Fatalf("unexpected r0: %+v", r0)
	}
	for i := 1; i < 30; i++ {
		f := uint32(100 + i)
		if i%7 == 0 {
			garbage := float64(999999999)
			r := c.Feed(&garbage, false, false, &f, nil)
			if !r.Interpolated {
				t.Fatalf("expected interpolated at i=%d", i)
			}
		} else {
			ts := base + float64(i*66)
			r := c.Feed(&ts, true, false, &f, nil)
			if r.Interpolated {
				t.Fatalf("unexpected interpolated at i=%d", i)
			}
		}
	}
	if nom := c.NominalMS(); nom < 60 || nom > 70 {
		t.Fatalf("expected learned nominal ~66ms, got %.2f", nom)
	}
}

func TestAudioTimelineEvenStepsNoDropouts(t *testing.T) {
	at := NewAudioTimeline(16000)
	at.TimestampMS(999, 16000)
	prev := at.TimestampMS(1000, 16000)
	for k := 1; k < 1000; k++ {
		sec := uint32(1000 + (k*64)/1000)
		cur := at.TimestampMS(sec, 16000)
		step := math.Round((cur-prev)*1000) / 1000
		if step != 64.0 {
			t.Fatalf("at k=%d expected exact 64.0ms step, got %.3f", k, step)
		}
		prev = cur
	}
	if at.NResync != 0 {
		t.Fatalf("expected 0 resyncs on healthy stream, got %d", at.NResync)
	}
}

func TestAVTimelineSharedBaseAndRebase(t *testing.T) {
	now := time.Unix(1780000000, 0)
	av := NewAVTimeline()
	av.clock = func() time.Time { return now }

	// Garbage video ts must NOT seed base.
	badTS := int64(9999999999)
	v0 := av.Video(&badTS, false, true, nil, nil)
	if v0.PTSMS != 0 || av.hasBase {
		t.Fatalf("garbage ts must not seed base: v0=%+v hasBase=%v", v0, av.hasBase)
	}

	// Audio seeds base at 1780000000000ms.
	sec0 := uint32(1780000000)
	a0 := av.Audio(&sec0, true, 16000)
	a1 := av.Audio(&sec0, true, 16000)
	if a0.PTSMS != 0 || a1.PTSMS != 64 {
		t.Fatalf("unexpected audio PTS: a0=%.1f a1=%.1f", a0.PTSMS, a1.PTSMS)
	}

	// Video +1s on same epoch.
	v1TS := int64(1780000001000)
	v1 := av.Video(&v1TS, true, true, nil, nil)
	if v1.PTSMS != 1000 {
		t.Fatalf("expected v1 PTS 1000, got %.1f", v1.PTSMS)
	}

	// Simulate camera reboot across reconnect (camera clock jumped back 1 hour, 5s wall time elapsed).
	now = now.Add(5 * time.Second)
	av.MarkDiscontinuity()
	rebootTS := int64(1779996400000)
	v2 := av.Video(&rebootTS, true, true, nil, nil)
	if av.NRebase != 1 || math.Abs(v2.PTSMS-6000) > 10 {
		t.Fatalf("expected rebase to ~6000ms, got %.1f (rebased=%d)", v2.PTSMS, av.NRebase)
	}
}
