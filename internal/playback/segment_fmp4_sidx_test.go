package playback

import (
	"bytes"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/seekablebuffer"
	"github.com/stretchr/testify/require"
)

func TestSeekIndexPrefix(t *testing.T) {
	part := fmp4.Part{SequenceNumber: 1, Tracks: []*fmp4.PartTrack{{ID: 1, Samples: []*fmp4.Sample{{Duration: 1000, Payload: []byte{3, 4}}}}}}
	var buf seekablebuffer.Buffer
	require.NoError(t, part.Marshal(&buf))
	init := &fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: 1000}}}
	for _, prefix := range []string{"", "\x00\x00\x00\x08free", "\x00\x00\x00\x08free\x00\x00\x00\x08sidx\x00\x00\x00\x08sidx"} {
		m := &muxerMP4{}
		m.writeInit(init)
		d, err := segmentFMP4MuxParts(t.Context(), bytes.NewReader(append([]byte(prefix), buf.Bytes()...)), 0, time.Second, init.Tracks, m)
		require.NoError(t, err)
		require.Equal(t, time.Second, d)
		p, err := m.tracks[0].Samples[0].GetPayload()
		require.NoError(t, err)
		require.Equal(t, []byte{3, 4}, p)
	}
}
