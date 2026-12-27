package callaudio

import (
	"encoding/json"
	"errors"

	"github.com/pion/webrtc/v4"
)

// MAX web signaling as described by max-api-docs and maxcalls. Never log the
// raw envelope, SDP or ICE candidates. This prototype has no external dialer.
type signalData struct {
	SDP       *webrtc.SessionDescription `json:"sdp,omitempty"`
	Candidate *webrtc.ICECandidateInit   `json:"candidate,omitempty"`
}

type signalMessage struct {
	Type            string     `json:"type,omitempty"`
	Notification    string     `json:"notification,omitempty"`
	Command         string     `json:"command,omitempty"`
	Sequence        int        `json:"sequence,omitempty"`
	ParticipantID   int64      `json:"participantId,omitempty"`
	ParticipantType string     `json:"participantType,omitempty"`
	Data            signalData `json:"data"`
}

var errSignal = errors.New("unsupported call signaling message")

func (d signalData) valid(kind webrtc.SDPType) bool {
	if d.SDP != nil {
		return d.Candidate == nil && d.SDP.Type == kind && d.SDP.SDP != ""
	}
	return d.Candidate != nil && d.Candidate.Candidate != "" && len(d.Candidate.Candidate) <= 4096
}

// Require attribution to the selected signaling participant. The ID is
// assigned within the call, not the MAX address book user ID.
func readOfferSignal(raw []byte, participant int64) (signalData, error) {
	var msg signalMessage
	if len(raw) > 128*1024 || participant <= 0 || json.Unmarshal(raw, &msg) != nil ||
		msg.Type != "notification" || msg.Notification != "transmitted-data" || msg.Command != "" ||
		msg.ParticipantType != "USER" || msg.ParticipantID != participant || !msg.Data.valid(webrtc.SDPTypeOffer) {
		return signalData{}, errSignal
	}
	return msg.Data, nil
}

func answerSignal(data signalData, participant int64, seq int) ([]byte, error) {
	if participant <= 0 || seq < 1 || !data.valid(webrtc.SDPTypeAnswer) {
		return nil, errSignal
	}
	return json.Marshal(signalMessage{Command: "transmit-data", ParticipantID: participant, ParticipantType: "USER", Sequence: seq, Data: data})
}
