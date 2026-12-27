package callaudio

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/pion/webrtc/v4"
)

// Pass SDP and candidates separately. Simulate only the JSON envelopes, without
// a remote signaling service, user login, STUN, TURN or a real participant.
func exchange(t *testing.T, ctx context.Context, from, to *endpoint, sdp webrtc.SessionDescription) {
	t.Helper()
	const participant int64 = 12345
	sequence := 4
	transfer := func(d signalData) signalData {
		if sdp.Type == webrtc.SDPTypeOffer {
			wire, err := json.Marshal(map[string]any{"type": "notification", "notification": "transmitted-data", "participantId": participant, "participantType": "USER", "data": d})
			check(t, err)
			parsed, err := readOfferSignal(wire, participant)
			check(t, err)
			return parsed
		}
		wire, err := answerSignal(d, participant, sequence)
		check(t, err)
		var cmd signalMessage
		check(t, json.Unmarshal(wire, &cmd))
		if cmd.Command != "transmit-data" || cmd.ParticipantID != participant || cmd.ParticipantType != "USER" || cmd.Sequence != sequence {
			t.Fatal("wrong answer routing")
		}
		sequence++
		return cmd.Data
	}

	candidates := make(chan *webrtc.ICECandidate, 16)
	from.pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		select {
		case candidates <- c:
		case <-ctx.Done():
		}
	})
	check(t, from.pc.SetLocalDescription(sdp))
	remote := transfer(signalData{SDP: &sdp})
	if strings.Contains(remote.SDP.SDP, "a=candidate:") {
		t.Fatal("expected candidates outside SDP")
	}
	check(t, to.pc.SetRemoteDescription(*remote.SDP))
	n := 0
	for {
		select {
		case c := <-candidates:
			if c == nil {
				if n == 0 {
					t.Fatal("no ICE candidates")
				}
				return
			}
			n++
			candidate := c.ToJSON()
			remote := transfer(signalData{Candidate: &candidate})
			check(t, to.pc.AddICECandidate(*remote.Candidate))
		case <-ctx.Done():
			t.Fatal("ICE gathering timed out")
		}
	}
}

func TestSignalScope(t *testing.T) {
	const wire = `{"type":"notification","notification":"transmitted-data","participantId":1125899996294935,"participantType":"USER","data":{"candidate":{"candidate":"candidate:1 1 udp 1 127.0.0.1 9000 typ host","sdpMid":"0","sdpMLineIndex":0}}}`
	const peer = 1125899996294935
	if _, err := readOfferSignal([]byte(wire), peer); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"{}", strings.Repeat("x", 128*1024+1), strings.Replace(wire, "transmitted-data", "hungup", 1),
		strings.Replace(wire, "USER", "GROUP", 1), strings.Replace(wire, "4935", "4936", 1),
		strings.Replace(wire, `"data":{`, `"data":{"sdp":{"type":"offer","sdp":"private"},`, 1),
	} {
		if _, err := readOfferSignal([]byte(raw), peer); err != errSignal {
			t.Fatal("invalid notification accepted")
		}
	}
}
