package bridge

import (
	"bytes"
	"context"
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

// File names and MIME types vary by recorder. An audio attachment alone is
// insufficient to identify a voice note (e.g. an uploaded music track).
func matrixVoiceWave(evt *event.Event) []byte {
	msg, _ := evt.Content.Parsed.(*event.MessageEventContent)
	raw := evt.Content.Raw
	typ, _ := raw["msgtype"].(string)
	if msg != nil {
		typ = string(msg.MsgType)
	}
	if typ != "m.audio" && typ != "m.file" {
		return nil
	}
	voice := msg != nil && msg.MSC3245Voice != nil
	for _, key := range []string{"org.matrix.msc3245.voice", "org.matrix.msc3245.voice.v2", "org.matrix.msc2516.voice", "m.voice"} {
		if raw[key] != nil {
			voice = true
		}
	}
	if !voice {
		return nil
	}
	// MSC1767 amplitudes are 0..1024. The MAX recorder uses 80 values
	// with only the low seven bits set, even for full-scale peaks.
	wave := make([]byte, 80)
	if msg != nil && msg.MSC1767Audio != nil && len(msg.MSC1767Audio.Waveform) > 0 {
		samples := msg.MSC1767Audio.Waveform
		for i := range wave {
			value := samples[i*len(samples)/len(wave)]
			wave[i] = byte((min(1024, max(0, value))*127 + 512) / 1024)
		}
	}
	return wave
}

// Some mobile MP4/M4A recordings need a seekable input. Always re-encode,
// even for Ogg, since MAX checks the codec parameters as well as the container.
func encodeMAXVoice(ctx context.Context, data []byte) ([]byte, int, error) {
	f, err := os.CreateTemp("", "matrix-voice-*")
	if err != nil {
		return nil, 0, err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return nil, 0, errors.New("cannot store recording")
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
		return nil, 0, errors.New("voice encoding failed")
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
		return nil, 0, errors.New("empty recording")
	}
	return ogg, ms, nil
}

func sendMatrixVoice(ctx context.Context, client *maxgo.Client, room id.RoomID, eventID id.EventID, chatID, replyTo int64, data, wave []byte) {
	ogg, duration, err := encodeMAXVoice(ctx, data)
	if err != nil {
		log.Printf("[Voice ERROR] Conversion failed (%T)", err)
		sendEncryptedNotice(ctx, room, "Не удалось преобразовать голосовое сообщение. Запись не отправлена в MAX.")
		return
	}
	upload, err := client.UploadVoice(ctx, ogg)
	if err != nil {
		log.Printf("[Voice ERROR] Upload failed: %v", err)
		sendEncryptedNotice(ctx, room, "Не удалось загрузить голосовое сообщение в MAX.")
		return
	}
	cid := client.NextCID()
	registerOutgoingCID(cid, eventID)
	if err = client.SendVoiceWithReplyCID(ctx, chatID, cid, upload, duration, wave, replyTo); err != nil {
		rollbackOutgoingCID(cid)
		log.Printf("[Voice ERROR] Send not confirmed (%T)", err)
		sendEncryptedNotice(ctx, room, "MAX не подтвердил отправку голосового сообщения. Проверь чат в MAX перед повторной отправкой.")
	}
}
