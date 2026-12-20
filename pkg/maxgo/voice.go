package maxgo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
)

// UploadVoice requests an audio slot on the video service. A document fileId
// cannot be used as an audioId, even if the uploaded bytes are Ogg Opus.
func (c *Client) UploadVoice(ctx context.Context, ogg []byte) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	audioID, _, url, err := c.requestUploadItem(ctx, OpcodeGetVideoUploadURL, "videoId", "voice", map[string]interface{}{
		"count": 1, "type": 2, "uploaderType": 1, "profile": false,
	})
	if err != nil || audioID == 0 || url == "" {
		return 0, errors.New("voice upload slot unavailable")
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="file"; filename="voice.ogg"`)
	h.Set("Content-Type", "audio/ogg")
	part, err := w.CreatePart(h)
	if err != nil {
		return 0, err
	}
	if _, err = part.Write(ogg); err != nil {
		return 0, err
	}
	if err = w.Close(); err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &body)
	if err != nil {
		return 0, errors.New("invalid voice upload URL")
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("User-Agent", DefaultUA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// Network errors may include a signed upload URL.
		return 0, errors.New("voice upload request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("voice upload HTTP %d", resp.StatusCode)
	}
	// The upload service also returns validation errors with HTTP 200.
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024+1))
	if err != nil || len(data) > 64*1024 {
		return 0, errors.New("invalid voice upload response")
	}
	if err = checkVoiceUploadResponse(bytes.TrimSpace(data)); err != nil {
		return 0, err
	}
	return audioID, nil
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
func (c *Client) SendVoiceWithReplyCID(ctx context.Context, chatID, cid, audioID int64, durationMS int, wave []byte, replyTo int64) error {
	c.mu.Lock()
	if chatID == c.viewerID {
		chatID = 0
	}
	c.mu.Unlock()
	msg := MessageBody{
		CID: NewMaxID(cid),
		Attaches: []map[string]interface{}{{
			"_type": "AUDIO", "audioId": NewMaxID(audioID), "duration": durationMS, "wave": wave,
		}},
	}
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
		c.WaitForFileReady(ctx, audioID, 5*time.Second)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = send()
	}
	return err
}
