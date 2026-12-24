package recorder

import (
	"bytes"
	"context"
	"encoding/binary"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	mcodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type seekTestLog struct{}

func (seekTestLog) Log(logger.Level, string, ...any) {}

// An optional 15s AUD-delimited H264 fixture lets the same test produce
// a decodable one-hour recording, without a camera or an hour's wait.
func TestSidxHour(t *testing.T) {
	t.Setenv("APEX_FMP4_SIDX", "1")
	path := filepath.Join(t.TempDir(), "hour.mp4")
	codec := &mcodecs.H264{SPS: h264DefaultSPS, PPS: h264DefaultPPS}
	var frames []*fmp4.Sample
	if input := os.Getenv("SIDX_TEST_H264"); input != "" {
		data, err := os.ReadFile(input)
		require.NoError(t, err)
		var nals h264.AnnexB
		for _, chunk := range bytes.Split(data, []byte{0, 0, 0, 1, 9})[1:] {
			var sub h264.AnnexB
			require.NoError(t, sub.Unmarshal(append([]byte{0, 0, 0, 1, 9}, chunk...)))
			nals = append(nals, sub...)
		}
		var au [][]byte
		flush := func() {
			if len(au) > 0 {
				v, err := fmp4.NewSampleH264(0, au)
				require.NoError(t, err)
				frames = append(frames, v)
				au = nil
			}
		}
		for _, n := range nals {
			switch n[0] & 31 {
			case 9:
				flush()
			case 7:
				codec.SPS = n
			case 8:
				codec.PPS = n
			case 1, 5:
				au = append(au, n)
			}
		}
		flush()
		require.Len(t, frames, 150)
		if dest := os.Getenv("SIDX_TEST_DIR"); dest != "" {
			path = filepath.Join(dest, "hour.mp4")
			_, statErr := os.Stat(path)
			require.ErrorIs(t, statErr, os.ErrNotExist)
		}
	} else {
		for j := 0; j < 150; j++ {
			frames = append(frames, &fmp4.Sample{IsNonSyncSample: j != 0, Payload: []byte{0, 0, 0, 1, 0x65}})
		}
	}
	ri := &recorderInstance{location: time.UTC, pathFormat2: path, partDuration: 15 * time.Second, segmentDuration: time.Hour, maxPartSize: 64 << 20, parent: seekTestLog{}, onSegmentCreate: func(string) {}, onSegmentComplete: func(_ string, d time.Duration) { require.Equal(t, time.Hour, d) }}
	f := &formatFMP4{ri: ri, hasVideo: true}
	tr := &formatFMP4Track{id: 1, clockRate: 90000, codec: codec, f: f}
	tr.initialize()
	f.tracks = []*formatFMP4Track{tr}
	s := &formatFMP4Segment{f: f, startNTP: time.Now()}
	s.initialize()
	for j := 0; j < 36000; j++ {
		v := frames[j%150]
		v.Duration = 9000
		require.NoError(t, s.write(tr, &formatFMP4Sample{Sample: v}, time.Duration(j)*100*time.Millisecond))
		if j == 151 {
			_, _, err := recordstore.SegmentFMP4ReadHeaderAndDuration(context.Background(), path)
			require.NoError(t, err)
		}
	}
	require.NoError(t, s.close())
	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	b := make([]byte, 4096)
	_, err = file.ReadAt(b, 0)
	require.NoError(t, err)
	i := bytes.Index(b, []byte("sidx")) - 4
	require.Positive(t, i)
	be := binary.BigEndian
	require.Equal(t, uint16(240), be.Uint16(b[i+38:]))
	pos := int64(i + 40 + 240*12)
	for j := 0; j < 240; j++ {
		r := b[i+40+j*12:]
		require.Equal(t, uint32(1350000), be.Uint32(r[4:]))
		var h [8]byte
		_, err = file.ReadAt(h[:], pos)
		require.NoError(t, err)
		require.Equal(t, "moof", string(h[4:]))
		pos += int64(be.Uint32(r))
	}
	st, err := file.Stat()
	require.NoError(t, err)
	require.Equal(t, st.Size(), pos)
}

func TestSidxMultiTrack(t *testing.T) {
	video := &formatFMP4Track{id: 1, clockRate: 90000, codec: &mcodecs.H264{}}
	audio := &formatFMP4Track{id: 2, clockRate: 48000, codec: &mcodecs.Opus{}}
	video.initialize()
	audio.initialize()
	x := newSegmentIndex([]*formatFMP4Track{audio, video}, time.Hour, 15*time.Second)
	start := int64(x.space)
	for i := 0; i < 3; i++ {
		p := &formatFMP4Part{partTracks: map[*formatFMP4Track]*fmp4.PartTrack{
			video: {BaseTime: uint64(i * 90000), Samples: []*fmp4.Sample{{Duration: 90000, IsNonSyncSample: i == 1}}},
			audio: {BaseTime: uint64(i * 48000), Samples: []*fmp4.Sample{{Duration: 48000}}},
		}}
		x.add(p, start+int64((i+1)*500))
	}
	b, err := x.encode()
	require.NoError(t, err)
	be := binary.BigEndian
	i := int(be.Uint32(b))
	for j, scale := range []uint32{90000, 48000} {
		h := b[i:]
		require.Equal(t, "sidx", string(h[4:8]))
		require.Equal(t, uint32(j+1), be.Uint32(h[12:]))
		require.Equal(t, scale, be.Uint32(h[16:]))
		require.Equal(t, uint16(2), be.Uint16(h[38:]))
		require.Equal(t, uint32(1000), be.Uint32(h[40:]))
		require.Equal(t, 2*scale, be.Uint32(h[44:]))
		i += int(be.Uint32(h))
		require.Equal(t, uint64(len(b)-i), be.Uint64(h[28:]))
	}
	x.tracks[0].entries[0].end = 1 << 32
	_, err = x.encode()
	require.Error(t, err)
	x.tracks[0].entries[0].end = start + 1000
	x.tracks[0].endPTS = 1 << 34
	_, err = x.encode()
	require.Error(t, err)
}
