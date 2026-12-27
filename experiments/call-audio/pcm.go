//go:build cgo && libopus

package callaudio

/*
#cgo pkg-config: opus
#include <opus.h>
*/
import "C"

import (
	"errors"
	"unsafe"
)

// Match the native MatrixRTC test source: 48 kHz mono, signed PCM, 10 ms.
// These frames are plaintext audio. They belong to a single call, in memory.
type pcmFrame [480]int16

type opusInput struct {
	decoder *C.OpusDecoder
	partial pcmFrame
	used    int
}

func newOpusInput() (*opusInput, error) {
	var status C.int
	decoder := C.opus_decoder_create(48000, 1, &status)
	if decoder == nil || status != C.OPUS_OK {
		return nil, errors.New("cannot start Opus decoder")
	}
	return &opusInput{decoder: decoder}, nil
}

func (in *opusInput) close() {
	if in.decoder != nil {
		C.opus_decoder_destroy(in.decoder)
		*in = opusInput{}
	}
}

// A packet can span several frames, or only a fraction of a frame.
// Packet loss and reordering must be handled before this step.
func (in *opusInput) decode(payload []byte) ([]pcmFrame, error) {
	if in.decoder == nil || len(payload) == 0 || len(payload) > 65535 {
		return nil, errors.New("invalid input to Opus decoder")
	}
	var samples [5760]int16 // maximum 120 ms of audio
	n := int(C.opus_decode(in.decoder, (*C.uchar)(unsafe.Pointer(&payload[0])), C.opus_int32(len(payload)),
		(*C.opus_int16)(unsafe.Pointer(&samples[0])), C.int(len(samples)), 0))
	if n < 0 {
		return nil, errors.New("cannot decode Opus packet")
	}
	out := make([]pcmFrame, 0, (in.used+n)/len(in.partial))
	for left := samples[:n]; len(left) > 0; {
		copied := copy(in.partial[in.used:], left)
		in.used += copied
		left = left[copied:]
		if in.used == len(in.partial) {
			out = append(out, in.partial)
			in.used = 0
		}
	}
	return out, nil
}

type opusOutput struct {
	encoder *C.OpusEncoder
	first   pcmFrame
	waiting bool
}

func newOpusOutput() (*opusOutput, error) {
	var status C.int
	encoder := C.opus_encoder_create(48000, 1, C.OPUS_APPLICATION_VOIP, &status)
	if encoder == nil || status != C.OPUS_OK {
		return nil, errors.New("cannot start Opus encoder")
	}
	return &opusOutput{encoder: encoder}, nil
}

func (out *opusOutput) close() {
	if out.encoder != nil {
		C.opus_encoder_destroy(out.encoder)
		*out = opusOutput{}
	}
}

// Combine two 10 ms captures into one 20 ms Opus payload.
func (out *opusOutput) push(frame pcmFrame) ([]byte, error) {
	if out.encoder == nil {
		return nil, errors.New("closed Opus encoder")
	}
	if !out.waiting {
		out.first = frame
		out.waiting = true
		return nil, nil
	}
	pcm := [2]pcmFrame{out.first, frame}
	out.waiting = false
	payload := make([]byte, 1275)
	n := int(C.opus_encode(out.encoder, (*C.opus_int16)(unsafe.Pointer(&pcm[0][0])), 960,
		(*C.uchar)(unsafe.Pointer(&payload[0])), C.opus_int32(len(payload))))
	if n <= 0 {
		return nil, errors.New("cannot encode Opus packet")
	}
	return payload[:n], nil
}
