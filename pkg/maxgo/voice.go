package maxgo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// VoiceUpload keeps the audio reference and its upload token together.
type VoiceUpload struct {
	audioID int64
	token   string
}

// UploadVoice requests an audio slot on the video service. A document fileId
// cannot be used as an audioId, even if the uploaded bytes are Ogg Opus.
func (c *Client) UploadVoice(ctx context.Context, ogg []byte) (VoiceUpload, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if len(ogg) == 0 {
		return VoiceUpload{}, errors.New("voice upload data is empty")
	}
	audioID, token, url, err := c.requestUploadItem(ctx, OpcodeGetVideoUploadURL, "videoId", "voice", map[string]interface{}{
		"count": 1, "type": 2, "uploaderType": 1,
	})
	if err != nil || (audioID == 0 && token == "") || url == "" {
		return VoiceUpload{}, errors.New("voice upload slot unavailable")
	}
	// Direct voice slots expect the Ogg stream itself and a byte range.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(ogg))
	if err != nil {
		return VoiceUpload{}, errors.New("invalid voice upload URL")
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Disposition", "attachment; filename=voice.ogg")
	req.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(ogg)-1, len(ogg)))
	req.Header.Set("User-Agent", DefaultUA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// Network errors may include a signed upload URL.
		return VoiceUpload{}, errors.New("voice upload request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return VoiceUpload{}, fmt.Errorf("voice upload HTTP %d", resp.StatusCode)
	}
	// The upload service also returns validation errors with HTTP 200.
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024+1))
	if err != nil || len(data) > 64*1024 {
		return VoiceUpload{}, errors.New("invalid voice upload response")
	}
	if err = checkVoiceUploadResponse(bytes.TrimSpace(data)); err != nil {
		return VoiceUpload{}, err
	}
	return VoiceUpload{audioID: audioID, token: token}, nil
}

func checkVoiceUploadResponse(data []byte) error {
	if len(data) == 0 || bytes.Equal(data, []byte("OK")) {
		return nil
	}
	var result map[string]any
	if json.Unmarshal(data, &result) != nil || result == nil {
		return errors.New("invalid voice upload response")
	}
	for _, field := range []string{"error_data", "error_code", "errorCode", "error"} {
		switch result[field] {
		case nil, "", "0", float64(0), false:
		case "AUDIO_VALIDATION_FAILED":
			return errors.New("MAX rejected voice format")
		default:
			return errors.New("MAX rejected voice upload")
		}
	}
	return nil
}

// SendVoiceWithReplyCID waits for the server acknowledgement while leaving the
// normal response handler in charge of the Matrix event -> MAX message mapping.
func (c *Client) SendVoiceWithReplyCID(ctx context.Context, chatID, cid int64, upload VoiceUpload, durationMS int, wave []byte, replyTo int64) error {
	c.mu.Lock()
	if chatID == c.viewerID {
		chatID = 0
	}
	c.mu.Unlock()
	// The MAX recorder reports at least one second, including for shorter
	// clips. This affects the attachment metadata only.
	attach := map[string]any{"_type": "AUDIO", "duration": max(1000, durationMS), "wave": wave}
	if upload.audioID != 0 {
		attach["audioId"] = NewMaxID(upload.audioID)
	}
	if upload.token != "" {
		attach["token"] = upload.token
	}
	msg := MessageBody{CID: NewMaxID(cid), Attaches: []map[string]any{attach}}
	if replyTo != 0 {
		msg.Link = map[string]interface{}{"messageId": NewMaxID(replyTo), "type": "REPLY"}
	}
	payload := SendMessagePayload{ChatID: chatID, Message: msg}
	send := func() error {
		sendCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		_, err := c.SendPacketWithResponse(sendCtx, 0, OpcodeSendMessage, payload)
		return err
	}
	err := send()
	var rejection *serverError
	if errors.As(err, &rejection) && strings.HasSuffix(rejection.code, ".not.ready") {
		// Only retry an explicit rejection. A lost ACK may mean delivery succeeded.
		c.WaitForFileReady(ctx, upload.audioID, 5*time.Second)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = send()
	}
	return err
}
