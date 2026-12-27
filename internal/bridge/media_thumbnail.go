package bridge

import (
	"bytes"
	"context"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix/event"
)

const maxThumbnailBytes = 2 << 20

func extractVideoThumbnail(ctx context.Context, videoData []byte) ([]byte, error) {
	tmpFile, err := os.CreateTemp("", "max-video-thumb-*.mp4")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmpFile.Name())
	_, err = tmpFile.Write(videoData)
	if closeErr := tmpFile.Close(); err != nil || closeErr != nil {
		return nil, errors.New("cannot store temporary video")
	}
	ffCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// A later frame avoids a black intro. Short clips may have only the first frame.
	for _, seek := range []string{"0.5", "0"} {
		cmd := exec.CommandContext(ffCtx, "ffmpeg", "-nostdin", "-loglevel", "error",
			"-protocol_whitelist", "file", "-format_whitelist", "mov,matroska,webm,avi,mpegts,mpeg,flv",
			"-ss", seek, "-threads", "1", "-i", tmpFile.Name(), "-map", "0:v:0", "-an", "-sn", "-map_metadata", "-1", "-frames:v", "1",
			"-vf", "scale='min(640,iw)':'min(640,ih)':force_original_aspect_ratio=decrease", "-q:v", "4",
			"-threads", "1", "-f", "image2pipe", "-vcodec", "mjpeg", "pipe:1")
		if data, err := cmd.Output(); err == nil && len(data) > 0 && len(data) <= maxThumbnailBytes {
			return data, nil
		}
	}
	return nil, errors.New("cannot extract video preview")
}

func downloadThumbnail(ctx context.Context, url string) []byte {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", maxgo.DefaultUA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxThumbnailBytes+1))
	if err != nil || len(data) > maxThumbnailBytes {
		return nil
	}
	return data
}

// With required E2EE, derive the preview locally and upload it with its own
// attachment key. A failed preview must never prevent sending the video.
func addMediaThumbnail(ctx context.Context, info *event.FileInfo, url string, video []byte) {
	var data []byte
	var cfg image.Config
	var format string
	var err error
	if url != "" && !AppConfig.Bridge.Encryption.Require {
		data = downloadThumbnail(ctx, url)
		cfg, format, err = image.DecodeConfig(bytes.NewReader(data))
		if err != nil || (format != "jpeg" && format != "png") {
			log.Print("[Video Thumb WARN] No usable thumbnail from MAX")
			data = nil
		}
	}
	if len(data) == 0 && len(video) > 0 {
		data, err = extractVideoThumbnail(ctx, video)
		if err == nil {
			cfg, format, err = image.DecodeConfig(bytes.NewReader(data))
		}
		if err != nil {
			log.Print("[Video Thumb WARN] Frame extraction failed")
			return
		}
	}
	if len(data) == 0 {
		return
	}
	mime := "image/" + format
	mxc, file, err := uploadRelayMedia(ctx, data, mime)
	if err != nil {
		log.Printf("[Video Thumb WARN] Upload failed (%T)", err)
		return
	}
	info.ThumbnailURL, info.ThumbnailFile = mxc, file
	info.ThumbnailInfo = &event.FileInfo{Width: cfg.Width, Height: cfg.Height, MimeType: mime, Size: len(data)}
}
