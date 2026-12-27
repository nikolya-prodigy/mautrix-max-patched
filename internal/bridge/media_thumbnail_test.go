package bridge

import (
	"bytes"
	"encoding/json"
	"image"
	_ "image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"maunium.net/go/mautrix/event"
)

func testVideo(t *testing.T, duration string) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	videoPath := filepath.Join(t.TempDir(), "sample.mp4")
	out, err := exec.Command(
		"ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "color=c=blue:s=320x240:d="+duration,
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		videoPath,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("failed to generate test video: %v (%s)", err, out)
	}
	videoBytes, err := os.ReadFile(videoPath)
	if err != nil {
		t.Fatal(err)
	}

	return videoBytes
}

func TestExtractVideoThumbnail(t *testing.T) {
	thumb, err := extractVideoThumbnail(t.Context(), testVideo(t, "1"))
	if err != nil {
		t.Fatalf("extractVideoThumbnail failed: %v", err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(thumb))
	if err != nil || format != "jpeg" || cfg.Width != 320 || cfg.Height != 240 {
		t.Fatalf("unexpected thumbnail: format=%q size=%dx%d err=%v", format, cfg.Width, cfg.Height, err)
	}
}

func TestEncryptedVideoPreview(t *testing.T) {
	video := testVideo(t, "0.16") // forces retry at the first frame
	setupSyncPolicyTest(t, SyncConfig{})
	AppConfig.Bridge.Encryption.Require = true
	uploads := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Error("unexpected clear preview request")
			http.Error(w, "bad request", 400)
			return
		}
		data, _ := io.ReadAll(r.Body)
		uploads <- data
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"content_uri":"mxc://example.test/preview"}`)
	}))
	defer server.Close()
	if err := as.SetHomeserverURL(server.URL); err != nil {
		t.Fatal(err)
	}
	var info event.FileInfo
	addMediaThumbnail(t.Context(), &info, server.URL+"/must-not-fetch", video)
	if info.ThumbnailURL != "" || info.ThumbnailFile == nil || info.ThumbnailInfo == nil || info.ThumbnailInfo.Width != 320 {
		t.Fatal("missing encrypted preview metadata")
	}
	data := <-uploads
	if bytes.HasPrefix(data, []byte{0xff, 0xd8}) {
		t.Fatal("preview was uploaded in plaintext")
	}
	raw, err := json.Marshal(&info)
	if err != nil || bytes.Contains(raw, []byte(`"thumbnail_url"`)) {
		t.Fatal("unexpected preview metadata")
	}
	var received event.FileInfo
	if err = json.Unmarshal(raw, &received); err != nil || received.ThumbnailFile == nil {
		t.Fatal("missing thumbnail_file")
	}
	decoded, err := received.ThumbnailFile.Decrypt(data)
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(decoded))
	if err != nil || format != "jpeg" || cfg.Width != 320 || cfg.Height != 240 {
		t.Fatal("invalid decrypted JPEG")
	}
}

func TestInvalidVideoHasNoThumbnail(t *testing.T) {
	setupSyncPolicyTest(t, SyncConfig{})
	AppConfig.Bridge.Encryption.Require = true
	var info event.FileInfo
	addMediaThumbnail(t.Context(), &info, "", []byte("not a video"))
	if info.ThumbnailFile != nil || info.ThumbnailURL != "" || info.ThumbnailInfo != nil {
		t.Fatal("invalid video produced a preview")
	}
}
