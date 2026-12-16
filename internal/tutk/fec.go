package tutk

import (
	"encoding/binary"
	"sync"
)

const (
	fecBlockSize = 1044
	fecKeep      = 24
)

var (
	gfExp [512]byte
	gfLog [256]byte
	gfMul [256][256]byte

	fecCoefMu sync.RWMutex
	fecCoefs  = map[int]fecCoefPair{}
)

type fecCoefPair struct {
	co  []byte
	ico []byte
}

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = byte(x)
		gfLog[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11d
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
	for c := 0; c < 256; c++ {
		for b := 0; b < 256; b++ {
			if c == 0 || b == 0 {
				gfMul[c][b] = 0
			} else {
				gfMul[c][b] = gfExp[int(gfLog[c])+int(gfLog[b])]
			}
		}
	}
}

func getFECCoefficients(k int) ([]byte, []byte) {
	fecCoefMu.RLock()
	p, ok := fecCoefs[k]
	fecCoefMu.RUnlock()
	if ok {
		return p.co, p.ico
	}

	co := make([]byte, k)
	ico := make([]byte, k)
	for i := 0; i < k; i++ {
		num := byte(1)
		den := byte(1)
		for m := 0; m < k; m++ {
			if m != i {
				num = gfMul[num][byte(k^m)]
				den = gfMul[den][byte(i^m)]
			}
		}
		v := gfMul[num][gfExp[255-int(gfLog[den])]]
		co[i] = v
		ico[i] = gfExp[255-int(gfLog[v])]
	}

	fecCoefMu.Lock()
	fecCoefs[k] = fecCoefPair{co: co, ico: ico}
	fecCoefMu.Unlock()
	return co, ico
}

// FECRecover rebuilds the single missing member's bytes [44:] of a group of `size` fragments
// from `size-1` received members and the 1044-byte Reed-Solomon parity block.
func FECRecover(size int, members map[int][]byte, parityBlock []byte) (int, []byte, bool) {
	if len(parityBlock) != fecBlockSize || len(members) != size-1 {
		return 0, nil, false
	}
	missing := -1
	for m := 0; m < size; m++ {
		if _, ok := members[m]; !ok {
			if missing != -1 {
				return 0, nil, false
			}
			missing = m
		}
	}
	if missing == -1 {
		return 0, nil, false
	}

	co, ico := getFECCoefficients(size)
	acc := make([]byte, fecBlockSize)
	copy(acc, parityBlock)

	for pos, blk := range members {
		tbl := &gfMul[co[pos]]
		n := len(blk)
		if n > fecBlockSize {
			n = fecBlockSize
		}
		for i := 0; i < n; i++ {
			acc[i] ^= tbl[blk[i]]
		}
	}

	invTbl := &gfMul[ico[missing]]
	for i := 0; i < fecBlockSize; i++ {
		acc[i] = invTbl[acc[i]]
	}
	return missing, acc, true
}

type fecGroup struct {
	size    int
	members map[int][]byte
	parity  []byte
	hdr     []byte
	hpos    int
	hfrag   uint16
	done    bool
}

type fecTracker struct {
	groups map[uint16]*fecGroup
	order  []uint16

	ParitySeen uint64
	Recovered  uint64
	Bad        uint64
}

func newFECTracker() *fecTracker {
	return &fecTracker{
		groups: make(map[uint16]*fecGroup, fecKeep+2),
	}
}

func (f *fecTracker) Reset() {
	f.groups = make(map[uint16]*fecGroup, fecKeep+2)
	f.order = f.order[:0]
}

func hasNonZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return true
		}
	}
	return false
}

// Note feeds one decoded 0x0C frame to the FEC tracker. If this frame completes a
// group with exactly one missing fragment, it returns the rebuilt frame in standard
// post-invTranscode layout; otherwise nil.
func (f *fecTracker) Note(dec []byte) []byte {
	if len(dec) < 64 {
		return nil
	}
	size := int(dec[39])
	pos := int(dec[38])
	if size < 2 || pos > size {
		return nil
	}
	avlen := int(binary.LittleEndian.Uint16(dec[52:54]))
	isParity := pos == size
	if isParity {
		if len(dec) != 64+fecBlockSize || avlen != fecBlockSize || hasNonZero(dec[58:64]) {
			return nil
		}
		f.ParitySeen++
	} else {
		if avlen > 1024 || len(dec) != 64+avlen || !hasNonZero(dec[58:64]) {
			return nil
		}
	}

	gno := binary.LittleEndian.Uint16(dec[36:38])
	g, ok := f.groups[gno]
	if !ok || g.size != size {
		g = &fecGroup{
			size:    size,
			members: make(map[int][]byte, size),
		}
		f.groups[gno] = g
		if !ok {
			f.order = append(f.order, gno)
			for len(f.groups) > fecKeep && len(f.order) > 0 {
				oldest := f.order[0]
				f.order = f.order[1:]
				delete(f.groups, oldest)
			}
		}
	}
	if g.done {
		return nil
	}

	if isParity {
		p := make([]byte, fecBlockSize)
		copy(p, dec[64:64+fecBlockSize])
		g.parity = p
	} else if _, exists := g.members[pos]; !exists {
		m := make([]byte, len(dec)-44)
		copy(m, dec[44:])
		g.members[pos] = m
		if g.hdr == nil {
			h := make([]byte, 44)
			copy(h, dec[:44])
			g.hdr = h
			g.hpos = pos
			g.hfrag = binary.LittleEndian.Uint16(dec[46:48])
		}
	}

	if g.parity == nil || len(g.members) != size-1 {
		if len(g.members) == size {
			g.done = true
			g.members = nil
		}
		return nil
	}

	g.done = true
	m, blk, recovered := FECRecover(size, g.members, g.parity)
	hdr, hpos, hfrag := g.hdr, g.hpos, g.hfrag
	g.members = nil
	g.parity = nil
	if !recovered || hdr == nil {
		return nil
	}

	ln := int(binary.LittleEndian.Uint16(blk[8:10]))
	frag := binary.LittleEndian.Uint16(blk[2:4])
	expectedFrag := uint16(int(hfrag) + m - hpos)
	if ln > 1024 || hasNonZero(blk[20+ln:]) || !hasNonZero(blk[14:20]) || frag != expectedFrag {
		f.Bad++
		return nil
	}

	f.Recovered++
	out := make([]byte, 44+20+ln)
	copy(out[:44], hdr)
	copy(out[44:], blk[:20+ln])
	out[29] = 0
	out[38] = byte(m)
	return out
}
