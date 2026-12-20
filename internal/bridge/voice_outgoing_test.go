package bridge

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"maunium.net/go/mautrix/event"
)

func TestMatrixVoiceWave(t *testing.T) {
	for _, tc := range []struct {
		content string
		voice   bool
	}{
		{`{"msgtype":"m.audio","body":"Voice message","org.matrix.msc3245.voice":{},"org.matrix.msc1767.audio":{"waveform":[0,1024]}}`, true},
		{`{"msgtype":"m.audio","body":"recording.ogg","org.matrix.msc3245.voice":{}}`, true},
		{`{"msgtype":"m.audio","body":"voice.m4a","org.matrix.msc3245.voice.v2":{}}`, true},
		{`{"msgtype":"m.file","org.matrix.msc2516.voice":{}}`, true},
		{`{"msgtype":"m.audio","body":"music.ogg","org.matrix.msc1767.audio":{"duration":10000}}`, false},
		{`{"msgtype":"m.file","body":"voice.ogg"}`, false},
		{`{"msgtype":"m.video","org.matrix.msc3245.voice":{}}`, false},
	} {
		var e event.Event
		if err := json.Unmarshal([]byte(tc.content), &e.Content); err != nil {
			t.Fatal(err)
		}
		if err := e.Content.ParseRaw(event.EventMessage); err != nil {
			t.Fatal(err)
		}
		wave := matrixVoiceWave(&e)
		if (len(wave) == 80) != tc.voice {
			t.Errorf("wrong voice detection for %s", tc.content)
		}
	}
}

func TestVoiceWaveAmplitudeRange(t *testing.T) {
	var e event.Event
	e.Content.Parsed = &event.MessageEventContent{
		MsgType:      event.MsgAudio,
		MSC3245Voice: &event.MSC3245Voice{},
		MSC1767Audio: &event.MSC1767Audio{Waveform: []int{-10, 0, 512, 1024, 2048}},
	}
	wave := matrixVoiceWave(&e)
	if len(wave) != 80 {
		t.Fatalf("got %d bars", len(wave))
	}
	for i, value := range wave {
		want := []byte{0, 0, 64, 127, 127}[i/16]
		if value != want {
			t.Errorf("bar %d = %d, want %d", i, value, want)
		}
	}
}

func TestEncodeMAXVoice(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	for _, tc := range []struct{ ext, codec string }{{"m4a", "aac"}, {"ogg", "libopus"}, {"webm", "libopus"}} {
		t.Run(tc.ext, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "recording."+tc.ext)
			out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=600:duration=1.5", "-ac", "2", "-c:a", tc.codec, file).CombinedOutput()
			if err != nil {
				t.Fatalf("generate input: %v %s", err, out)
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			ogg, ms, err := encodeMAXVoice(t.Context(), data)
			if err != nil || ms < 1450 || ms > 1600 {
				t.Fatalf("duration %d, error %v", ms, err)
			}
			// OpusHead, version, channels and original sample rate in little endian.
			i := bytes.Index(ogg, []byte("OpusHead"))
			if i < 0 || len(ogg) < i+16 || ogg[i+9] != 1 || !bytes.Equal(ogg[i+12:i+16], []byte{0x80, 0xbb, 0, 0}) {
				t.Fatal("expected mono 48k Opus")
			}
		})
	}
	if _, _, err := encodeMAXVoice(t.Context(), []byte("bad audio")); err == nil {
		t.Fatal("accepted invalid recording")
	}
}
