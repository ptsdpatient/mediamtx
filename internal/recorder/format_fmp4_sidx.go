package recorder

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	amp4 "github.com/abema/go-mp4"
)

type seekEntry struct{ pts, end int64 }
type seekTrack struct {
	track   *formatFMP4Track
	entries []seekEntry
	endPTS  int64
	invalid bool
}
type segmentIndex struct {
	tracks       []*seekTrack
	pos, last    int64
	slots, space int
}

func newSegmentIndex(tracks []*formatFMP4Track, segment, part time.Duration) *segmentIndex {
	if len(tracks) == 0 || part <= 0 {
		return nil
	}
	x := &segmentIndex{slots: int(min(max(segment/part, 1), 65533)) + 2}
	// Put video first for the range player. Do not guess how independent
	// camera angles should be synchronized.
	videos := 0
	for _, t := range tracks {
		if t.initTrack.Codec.IsVideo() {
			videos++
			x.tracks = append(x.tracks, &seekTrack{track: t})
		}
	}
	if videos > 1 {
		return nil
	}
	for _, t := range tracks {
		if !t.initTrack.Codec.IsVideo() {
			x.tracks = append(x.tracks, &seekTrack{track: t})
		}
	}
	if len(tracks) > (16<<20)/(40+12*x.slots) {
		return nil
	}
	x.space = 8 + len(tracks)*(40+12*x.slots)
	return x
}

func (x *segmentIndex) reserve(f *os.File) error {
	pos, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	x.pos = pos
	x.last = pos + int64(x.space)
	buf := make([]byte, x.space)
	binary.BigEndian.PutUint32(buf, uint32(x.space))
	copy(buf[4:], "free")
	_, err = f.Write(buf)
	return err
}

// Only retain offsets and timestamps. A forced non-sync cut extends
// the preceding reference until the next independently decodable part.
func (x *segmentIndex) add(p *formatFMP4Part, end int64) {
	primary := p.partTracks[x.tracks[0].track]
	syncStart := primary != nil && len(primary.Samples) > 0 && !primary.Samples[0].IsNonSyncSample
	for _, t := range x.tracks {
		pt := p.partTracks[t.track]
		if pt == nil || len(pt.Samples) == 0 || end <= x.last {
			t.invalid = true
			continue
		}
		d := int64(pt.BaseTime)
		first := d + int64(pt.Samples[0].PTSOffset)
		for _, v := range pt.Samples {
			pts := d + int64(v.PTSOffset)
			first = min(first, pts)
			d += int64(v.Duration)
			t.endPTS = max(t.endPTS, pts+int64(v.Duration))
		}
		n := len(t.entries)
		if syncStart && n < x.slots {
			if first < 0 || (n > 0 && first <= t.entries[n-1].pts) || pt.Samples[0].IsNonSyncSample || first != int64(pt.BaseTime)+int64(pt.Samples[0].PTSOffset) {
				t.invalid = true
			}
			t.entries = append(t.entries, seekEntry{first, end})
		} else if n > 0 {
			t.entries[n-1].end = end
		} else {
			t.invalid = true
		}
	}
	x.last = end
}

func (x *segmentIndex) encode() ([]byte, error) {
	b := make([]byte, x.space)
	offset := len(b)
	be := binary.BigEndian
	for i := len(x.tracks) - 1; i >= 0; i-- {
		t := x.tracks[i]
		n := len(t.entries)
		if t.invalid || n == 0 || t.track.initTrack.TimeScale == 0 {
			return nil, fmt.Errorf("track %d has missing samples or unsafe timing", t.track.id)
		}
		size := 40 + 12*n
		offset -= size
		h := b[offset : offset+size]
		be.PutUint32(h, uint32(size))
		copy(h[4:], "sidx")
		h[8] = 1
		be.PutUint32(h[12:], uint32(t.track.initTrack.ID))
		be.PutUint32(h[16:], t.track.initTrack.TimeScale)
		be.PutUint64(h[20:], uint64(t.entries[0].pts))
		be.PutUint64(h[28:], uint64(len(b)-offset-size))
		be.PutUint16(h[38:], uint16(n))
		prev := x.pos + int64(x.space)
		for j, e := range t.entries {
			next := t.endPTS
			if j+1 < n {
				next = t.entries[j+1].pts
			}
			sz, d := e.end-prev, next-e.pts
			if sz <= 0 || sz > math.MaxInt32 || d <= 0 || d > math.MaxUint32 {
				return nil, fmt.Errorf("reference %d cannot be represented", j)
			}
			r := h[40+j*12:]
			be.PutUint32(r, uint32(sz))
			be.PutUint32(r[4:], uint32(d))
			be.PutUint32(r[8:], 0x90000000)
			prev = e.end
		}
		if prev != x.last {
			return nil, fmt.Errorf("incomplete reference coverage")
		}
	}
	be.PutUint32(b, uint32(offset))
	copy(b[4:], "free")
	return b, nil
}

func (x *segmentIndex) finish(f *os.File, warn func(string)) error {
	b, err := x.encode()
	if err != nil {
		warn("keeping unindexed fMP4: " + err.Error())
		return nil
	}
	// Read only the init, whose mvhd uses 1000 ticks/s in mediacommon.
	r := io.NewSectionReader(f, 0, x.pos)
	tk, err := amp4.ExtractBoxWithPayload(r, nil, amp4.BoxPath{amp4.BoxTypeMoov(), amp4.BoxTypeTrak(), amp4.BoxTypeTkhd()})
	if err != nil {
		return err
	}
	md, err := amp4.ExtractBoxWithPayload(r, nil, amp4.BoxPath{amp4.BoxTypeMoov(), amp4.BoxTypeTrak(), amp4.BoxTypeMdia(), amp4.BoxTypeMdhd()})
	if err != nil {
		return err
	}
	if len(tk) != len(md) {
		return fmt.Errorf("inconsistent track headers")
	}
	for i, h := range tk {
		tr := h.Payload.(*amp4.Tkhd)
		media := md[i].Payload.(*amp4.Mdhd)
		for _, t := range x.tracks {
			if uint32(t.track.initTrack.ID) != tr.TrackID {
				continue
			}
			if media.Timescale == 0 {
				return fmt.Errorf("zero timescale")
			}
			if err = putTrackDuration(f, h, tr.Version, 20, uint64(t.endPTS)*1000/uint64(media.Timescale)); err != nil {
				return err
			}
			if err = putTrackDuration(f, md[i], media.Version, 16, uint64(t.endPTS)); err != nil {
				return err
			}
		}
	}
	// Publish the smaller free box last. A crash during the body write
	// leaves the previous free box covering the unfinished indexes.
	if _, err = f.WriteAt(b[8:], x.pos+8); err != nil {
		return err
	}
	_, err = f.WriteAt(b[:4], x.pos)
	return err
}

func putTrackDuration(f *os.File, h *amp4.BoxInfoWithPayload, version uint8, delta int64, d uint64) error {
	pos := int64(h.Info.Offset+h.Info.HeaderSize) + delta
	var b [8]byte
	if version == 1 {
		binary.BigEndian.PutUint64(b[:], d)
		_, err := f.WriteAt(b[:], pos+8)
		return err
	}
	if version != 0 {
		return fmt.Errorf("unknown track header version")
	}
	if d >= math.MaxUint32 {
		return nil
	} // leave unknown instead of wrapping
	binary.BigEndian.PutUint32(b[:], uint32(d))
	_, err := f.WriteAt(b[:4], pos)
	return err
}
