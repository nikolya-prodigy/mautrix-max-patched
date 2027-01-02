// Package callaudio is a scoped audio experiment, independent of the bridge binary.
package callaudio

import (
	"fmt"
	"strings"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// relayOpus handles one stream for the lifetime of a single call. Drop the
// source connection's RTP extensions and CSRCs. Pion assigns a new SSRC and
// payload type for the destination and protects the new transport separately.
// Input must already be readable Opus (no MatrixRTC frame encryption here).
func relayOpus(src *webrtc.TrackRemote, dst interface{ WriteRTP(*rtp.Packet) error }) error {
	codec := src.Codec()
	if !strings.EqualFold(codec.MimeType, webrtc.MimeTypeOpus) || codec.ClockRate != 48000 || codec.Channels != 2 {
		return fmt.Errorf("expected opus/48000/2")
	}
	for {
		packet, _, err := src.ReadRTP()
		if err != nil {
			return err
		}
		out := &rtp.Packet{
			Header:  rtp.Header{Version: 2, Marker: packet.Marker, Timestamp: packet.Timestamp, SequenceNumber: packet.SequenceNumber},
			Payload: packet.Payload,
		}
		if err := dst.WriteRTP(out); err != nil {
			return err
		}
	}
}
