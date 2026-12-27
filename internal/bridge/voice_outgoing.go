package bridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const maxVoiceWaveBars = 80

// detectMatrixVoice inspects MSC3245/MSC2516/m.voice markers so regular audio files stay documents.
// If the client provided an MSC1767 waveform, it is resampled to 80 seven-bit amplitudes (0..127).
func detectMatrixVoice(evt *event.Event) (isVoice bool, wave []byte) {
	msg, _ := evt.Content.Parsed.(*event.MessageEventContent)
	raw := evt.Content.Raw
	typ, _ := raw["msgtype"].(string)
	if msg != nil {
		typ = string(msg.MsgType)
	}
	if typ != "m.audio" && typ != "m.file" {
		return false, nil
	}
	isVoice = msg != nil && msg.MSC3245Voice != nil
	for _, key := range []string{"org.matrix.msc3245.voice", "org.matrix.msc3245.voice.v2", "org.matrix.msc2516.voice", "m.voice"} {
		if raw[key] != nil {
			isVoice = true
		}
	}
	if !isVoice {
		return false, nil
	}
	if msg != nil && msg.MSC1767Audio != nil && len(msg.MSC1767Audio.Waveform) > 0 {
		samples := msg.MSC1767Audio.Waveform
		wave = make([]byte, maxVoiceWaveBars)
		for i := range wave {
			value := samples[i*len(samples)/len(wave)]
			wave[i] = byte((min(1024, max(0, value))*127 + 512) / 1024)
		}
	}
	return true, wave
}

// extractMAXWaveform decodes audio to mono 8 kHz s16le PCM and computes 80 seven-bit peak amplitudes.
func extractMAXWaveform(ctx context.Context, inputPath string) ([]byte, error) {
	pcmCmd := exec.CommandContext(ctx, "ffmpeg",
		"-nostdin",
		"-loglevel", "error",
		"-protocol_whitelist", "file",
		"-format_whitelist", "ogg,mov,matroska,webm,wav,mp3,aac,flac",
		"-i", inputPath,
		"-map", "0:a:0", "-vn", "-t", "3600",
		"-ac", "1",
		"-ar", "8000",
		"-f", "s16le",
		"pipe:1",
	)
	// Bound decoded audio to one hour. Discard ffmpeg diagnostics: they
	// can include local paths or untrusted media metadata.
	pcmBytes, err := pcmCmd.Output()
	if err != nil {
		return nil, errors.New("waveform extraction failed")
	}
	numSamples := len(pcmBytes) / 2
	if numSamples == 0 {
		return nil, errors.New("no PCM samples decoded for waveform")
	}
	wave := make([]byte, maxVoiceWaveBars)
	for i := range wave {
		start := (i * numSamples) / maxVoiceWaveBars
		end := ((i + 1) * numSamples) / maxVoiceWaveBars
		if end <= start {
			end = min(numSamples, start+1)
		}
		maxPeak := 0
		for j := start; j < end; j++ {
			s := int(int16(binary.LittleEndian.Uint16(pcmBytes[j*2:])))
			if s < 0 {
				s = -s
			}
			if s > maxPeak {
				maxPeak = s
			}
		}
		wave[i] = byte(min(127, (maxPeak*127+16384)/32768))
	}
	return wave, nil
}

// encodeMAXVoice transcodes any voice recording to mono 48 kHz Ogg Opus (32k) and returns duration in ms.
// When wave is nil, it extracts a live 80-bar waveform from the audio instead of returning zeros.
func encodeMAXVoice(ctx context.Context, data []byte, wave []byte) ([]byte, int, []byte, error) {
	f, err := os.CreateTemp("", "matrix-voice-*")
	if err != nil {
		return nil, 0, nil, err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return nil, 0, nil, errors.New("cannot store recording")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "quiet", "-nostats", "-progress", "pipe:2",
		"-protocol_whitelist", "file", "-format_whitelist", "ogg,mov,matroska,webm,wav,mp3,aac,flac",
		"-i", f.Name(), "-map", "0:a:0", "-map_metadata", "-1", "-vn",
		"-ac", "1", "-ar", "48000", "-c:a", "libopus", "-b:a", "32k", "-f", "ogg", "pipe:1")
	var progress bytes.Buffer
	cmd.Stderr = &progress
	ogg, err := cmd.Output()
	if err != nil || !bytes.HasPrefix(ogg, []byte("OggS")) {
		return nil, 0, nil, errors.New("voice encoding failed")
	}
	var ms int
	for _, line := range strings.Split(progress.String(), "\n") {
		if v, ok := strings.CutPrefix(line, "out_time_us="); ok {
			if us, err := strconv.Atoi(v); err == nil {
				ms = us / 1000
			}
		}
	}
	if ms <= 0 {
		return nil, 0, nil, errors.New("empty recording")
	}
	if len(wave) != maxVoiceWaveBars {
		computed, waveErr := extractMAXWaveform(ctx, f.Name())
		if waveErr != nil {
			log.Printf("[Voice WARN] Failed to compute waveform fallback: %v", waveErr)
			wave = make([]byte, maxVoiceWaveBars)
		} else {
			wave = computed
		}
	}
	return ogg, ms, wave, nil
}

func sendMatrixVoice(ctx context.Context, client *maxgo.Client, room id.RoomID, eventID id.EventID, chatID, replyTo int64, data, wave []byte) {
	ogg, duration, computedWave, err := encodeMAXVoice(ctx, data, wave)
	if err != nil {
		log.Printf("[Voice ERROR] Conversion failed (%T)", err)
		sendEncryptedNotice(ctx, room, "Не удалось преобразовать голосовое сообщение. Запись не отправлена в MAX.")
		return
	}
	upload, err := client.UploadVoice(ctx, ogg)
	if err != nil {
		log.Printf("[Voice ERROR] Upload failed (%T)", err)
		sendEncryptedNotice(ctx, room, "Не удалось загрузить голосовое сообщение в MAX.")
		return
	}
	cid := client.NextCID()
	registerOutgoingCID(cid, eventID)
	if err = client.SendVoiceWithReplyCID(ctx, chatID, cid, upload, duration, computedWave, replyTo); err != nil {
		rollbackOutgoingCID(cid)
		log.Printf("[Voice ERROR] Send not confirmed (%T)", err)
		sendEncryptedNotice(ctx, room, "MAX не подтвердил отправку голосового сообщения. Проверь чат в MAX перед повторной отправкой.")
	}
}
