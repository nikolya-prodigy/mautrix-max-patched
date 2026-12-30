package bridge

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
)

// convertToJPEG normalizes outgoing Matrix images (PNG, WebP, GIF, JPEG) to EXIF-free JPEG capped at 1920px.
func convertToJPEG(data []byte) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("failed to decode image for JPEG conversion: %w", err)
	}

	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()

	maxDim := 1920
	newW, newH := w, h
	if w > maxDim || h > maxDim {
		if w > h {
			newW = maxDim
			newH = (h * maxDim) / w
		} else {
			newH = maxDim
			newW = (w * maxDim) / h
		}
	}

	// Composite onto an opaque white RGBA canvas so transparent PNG/WebP images encode cleanly.
	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	draw.BiLinear.Scale(dst, dst.Bounds(), img, bounds, draw.Over, nil)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil {
		return nil, fmt.Errorf("jpeg.Encode failed: %w", err)
	}
	return buf.Bytes(), nil
}

func isGIF(data []byte) bool {
	return len(data) >= 3 && string(data[:3]) == "GIF"
}

// convertGIFToMP4 transcodes an animated GIF into an MP4 video using ffmpeg.
func convertGIFToMP4(gifData []byte) ([]byte, error) {
	tmpGIF, err := os.CreateTemp("", "bridge-gif-*.gif")
	if err != nil {
		return nil, fmt.Errorf("create temp GIF file: %w", err)
	}
	defer os.Remove(tmpGIF.Name())
	defer tmpGIF.Close()

	tmpMP4 := tmpGIF.Name() + ".mp4"
	defer os.Remove(tmpMP4)

	if _, err := tmpGIF.Write(gifData); err != nil {
		return nil, fmt.Errorf("write temp GIF: %w", err)
	}
	tmpGIF.Close()

	cmd := exec.Command("ffmpeg",
		"-y",
		"-i", tmpGIF.Name(),
		"-movflags", "faststart",
		"-pix_fmt", "yuv420p",
		"-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2",
		"-c:v", "libx264",
		"-preset", "fast",
		"-crf", "23",
		"-an",
		tmpMP4,
	)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg GIF→MP4 failed: %w, stderr: %s", err, stderr.String())
	}

	mp4Data, err := os.ReadFile(tmpMP4)
	if err != nil {
		return nil, fmt.Errorf("read MP4 output: %w", err)
	}

	log.Printf("[GIF→MP4] Converted %d bytes GIF → %d bytes MP4", len(gifData), len(mp4Data))
	return mp4Data, nil
}

func generatePhotoPreview(data []byte) (previewData []byte, width int, height int, err error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil || img == nil {
		log.Printf("[Photo Preview ERROR] image.Decode failed: %v", err)
		return nil, 0, 0, fmt.Errorf("failed to decode image for preview: %w", err)
	}

	bounds := img.Bounds()
	width = bounds.Dx()
	height = bounds.Dy()

	dst := image.NewRGBA(image.Rect(0, 0, 32, 32))
	draw.BiLinear.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Over, nil)

	tmpPNG, err := os.CreateTemp("", "bridge-preview-*.png")
	if err != nil {
		log.Printf("[Photo Preview ERROR] CreateTemp failed: %v", err)
		return nil, width, height, err
	}
	defer os.Remove(tmpPNG.Name())

	if err := png.Encode(tmpPNG, dst); err != nil {
		tmpPNG.Close()
		log.Printf("[Photo Preview ERROR] png.Encode failed: %v", err)
		return nil, width, height, err
	}
	tmpPNG.Close()

	tmpWebP := tmpPNG.Name() + ".webp"
	defer os.Remove(tmpWebP)

	cwebpBin := "cwebp"
	if path, err := exec.LookPath("cwebp"); err == nil {
		cwebpBin = path
	} else if _, err := os.Stat("/opt/homebrew/bin/cwebp"); err == nil {
		cwebpBin = "/opt/homebrew/bin/cwebp"
	} else if _, err := os.Stat("/usr/local/bin/cwebp"); err == nil {
		cwebpBin = "/usr/local/bin/cwebp"
	}

	cmd := exec.Command(cwebpBin, "-q", "30", "-resize", "32", "32", tmpPNG.Name(), "-o", tmpWebP)
	out, err := cmd.CombinedOutput()
	if err != nil {
		log.Printf("[Photo Preview ERROR] %s failed: %v, output: %s", cwebpBin, err, string(out))
		return nil, width, height, err
	}

	webpBytes, err := os.ReadFile(tmpWebP)
	if err != nil || len(webpBytes) == 0 {
		log.Printf("[Photo Preview ERROR] ReadFile %s failed: %v", tmpWebP, err)
		return nil, width, height, err
	}

	log.Printf("[Photo Preview SUCCESS] Generated valid binary WebP previewData (%d bytes), dimensions=%dx%d", len(webpBytes), width, height)
	return webpBytes, width, height, nil
}

func extractMatrixReplyTarget(evt *event.Event) id.EventID {
	if evt == nil {
		return ""
	}
	if msgContent, ok := evt.Content.Parsed.(*event.MessageEventContent); ok && msgContent != nil {
		if msgContent.RelatesTo != nil && msgContent.RelatesTo.InReplyTo != nil && msgContent.RelatesTo.InReplyTo.EventID != "" {
			return msgContent.RelatesTo.InReplyTo.EventID
		}
	}
	if evt.Content.Raw != nil {
		if relatesTo, ok := evt.Content.Raw["m.relates_to"].(map[string]interface{}); ok {
			if inReplyTo, ok := relatesTo["m.in_reply_to"].(map[string]interface{}); ok {
				if tEvtID, ok := inReplyTo["event_id"].(string); ok && tEvtID != "" {
					return id.EventID(tEvtID)
				}
			}
		}
	}
	return ""
}

func handleOutgoingMatrixImage(ctx context.Context, user *User, evt *event.Event, targetChatID int64, mediaURL id.ContentURIString, fileName string, fileEnc *attachment.EncryptedFile) {
	if evt == nil {
		return
	}
	roomID := evt.RoomID
	evtID := evt.ID
	replyTargetEventID := extractMatrixReplyTarget(evt)

	go func(targetUser *User, rID id.RoomID, chatID int64, mediaURI id.ContentURIString, fName string, enc *attachment.EncryptedFile, eventID id.EventID, replyEventID id.EventID) {
		var replyToMaxMsgID int64
		if replyEventID != "" {
			replyToMaxMsgID = getMaxMsgIDForEventID(replyEventID)
			if replyToMaxMsgID != 0 {
				log.Printf("[Matrix -> MAX Image Reply] Target EventID=%s mapped to MAX MsgID=%d", replyEventID, replyToMaxMsgID)
			} else {
				log.Printf("[Matrix -> MAX Image Reply WARN] Target EventID=%s not found in message_mappings", replyEventID)
			}
		}

		debugLog("[Matrix -> MAX Image] EventID=%s RoomID=%s MediaURI=%s FileName=%s Encrypted=%v ReplyTo=%d", eventID, rID, mediaURI, fName, enc != nil, replyToMaxMsgID)
		var client *maxgo.Client
		if targetUser != nil && targetUser.MaxClient != nil && targetUser.MaxClient.IsConnected() {
			client = targetUser.MaxClient
		}
		if client == nil || !client.IsConnected() {
			sendEncryptedNotice(ctx, rID, "Ошибка: ваш клиент MAX не подключен к серверу.")
			return
		}

		mxcParsed, err := id.ParseContentURI(string(mediaURI))
		if err != nil {
			log.Printf("[Matrix -> MAX Image ERROR] ParseContentURI failed: %v", err)
			sendEncryptedNotice(ctx, rID, fmt.Sprintf("Ошибка адреса изображения: %v", err))
			return
		}
		imgData, err := as.BotIntent().DownloadBytes(ctx, mxcParsed)
		if err != nil {
			log.Printf("[Matrix -> MAX Image ERROR] DownloadBytes failed: %v", err)
			sendEncryptedNotice(ctx, rID, fmt.Sprintf("Ошибка скачивания изображения из Matrix: %v", err))
			return
		}
		log.Printf("[Matrix -> MAX Image] Downloaded raw MXC bytes len=%d", len(imgData))

		if enc != nil {
			decryptedBytes, err := enc.Decrypt(imgData)
			if err != nil || len(decryptedBytes) == 0 {
				log.Printf("[Matrix -> MAX Image ERROR] Encrypted file decrypt failed: %v", err)
				sendEncryptedNotice(ctx, rID, fmt.Sprintf("Ошибка расшифровки изображения из Matrix: %v", err))
				return
			}
			imgData = decryptedBytes
			log.Printf("[Matrix -> MAX Image] Decrypted E2EE media attachment len=%d", len(imgData))
		}

		if isGIF(imgData) {
			log.Printf("[Matrix -> MAX GIF] Detected GIF animation, converting to MP4 video for MAX...")
			mp4Data, err := convertGIFToMP4(imgData)
			if err != nil {
				log.Printf("[Matrix -> MAX GIF Error] GIF to MP4 conversion failed: %v", err)
				sendEncryptedNotice(ctx, rID, fmt.Sprintf("Ошибка конвертации GIF: %v", err))
				return
			}
			videoFileID, videoToken, err := client.UploadFile(ctx, mp4Data, "animation.mp4")
			if err != nil {
				log.Printf("[Matrix -> MAX GIF ERROR] UploadFile (video) failed: %v", err)
				sendEncryptedNotice(ctx, rID, fmt.Sprintf("Ошибка загрузки GIF в MAX: %v", err))
				return
			}
			if videoToken != "" {
				sentFileTokens.Store(videoToken, true)
			}
			sentCID := client.NextCID()
			registerOutgoingCID(sentCID, eventID)
			_, err = client.SendFileMessageWithReplyCID(chatID, sentCID, videoFileID, videoToken, "animation.mp4", replyToMaxMsgID)
			if err != nil {
				if err == maxgo.ErrUnconfirmed {
					sendEncryptedNotice(ctx, rID, deliveryText("unknown"))
				} else {
					rollbackOutgoingCID(sentCID)
					sendEncryptedNotice(ctx, rID, "Не удалось отправить вложение в MAX.")
				}
			} else {
				log.Printf("[Matrix -> MAX GIF SUCCESS] Sent GIF as MP4 video (fileID=%d, cid=%d, replyTo=%d) to MAX ChatID=%d!", videoFileID, sentCID, replyToMaxMsgID, chatID)
			}
			return
		}

		converted, err := convertToJPEG(imgData)
		if err != nil {
			log.Printf("[Matrix -> MAX Error] Image conversion failed: %v", err)
			sendEncryptedNotice(ctx, rID, fmt.Sprintf("Ошибка конвертации изображения: %v", err))
			return
		}
		log.Printf("[Matrix -> MAX Image] Converted to JPEG len=%d", len(converted))

		uniqueFName := fmt.Sprintf("photo_%d.jpg", time.Now().UnixNano())
		photoToken, err := client.UploadPhoto(ctx, targetChatID, converted, uniqueFName)
		if err != nil {
			log.Printf("[Matrix -> MAX Image ERROR] UploadPhoto failed: %v", err)
			sendEncryptedNotice(ctx, rID, fmt.Sprintf("Ошибка загрузки фото в MAX: %v", err))
			return
		}
		if photoToken != "" {
			sentPhotoTokens.Store(photoToken, true)
		}
		log.Printf("[Matrix -> MAX Image] UploadPhoto success")

		previewData, imgW, imgH, previewErr := generatePhotoPreview(converted)
		if previewErr != nil {
			log.Printf("[Photo Preview WARN] Could not generate preview: %v", previewErr)
		}

		caption := strings.TrimSpace(fileName)
		if isAutoGeneratedFilename(caption) {
			caption = ""
		}

		sentCID := client.NextCID()
		registerOutgoingCID(sentCID, eventID)
		_, err = client.SendPhotoMessageFullWithReplyCID(chatID, sentCID, photoToken, caption, previewData, imgW, imgH, replyToMaxMsgID)
		if err != nil {
			if err == maxgo.ErrUnconfirmed {
				sendEncryptedNotice(ctx, rID, deliveryText("unknown"))
			} else {
				rollbackOutgoingCID(sentCID)
				sendEncryptedNotice(ctx, rID, "Не удалось отправить вложение в MAX.")
			}
		} else {
			log.Printf("[Matrix -> MAX Image SUCCESS] Sent inline photo card with previewData (%dx%d) (cid=%d, replyTo=%d) to MAX ChatID=%d!", imgW, imgH, sentCID, replyToMaxMsgID, chatID)
		}
	}(user, roomID, targetChatID, mediaURL, fileName, fileEnc, evtID, replyTargetEventID)
}

func handleOutgoingMatrixFile(ctx context.Context, user *User, evt *event.Event, targetChatID int64, mediaURL id.ContentURIString, fileName string, fileEnc *attachment.EncryptedFile) {
	if evt == nil {
		return
	}
	roomID := evt.RoomID
	evtID := evt.ID
	replyTargetEventID := extractMatrixReplyTarget(evt)
	isVoice, voiceWave := detectMatrixVoice(evt)

	go func(targetUser *User, rID id.RoomID, chatID int64, mediaURI id.ContentURIString, fName string, enc *attachment.EncryptedFile, eventID id.EventID, replyEventID id.EventID) {
		var replyToMaxMsgID int64
		if replyEventID != "" {
			replyToMaxMsgID = getMaxMsgIDForEventID(replyEventID)
			if replyToMaxMsgID != 0 {
				log.Printf("[Matrix -> MAX File Reply] Target EventID=%s mapped to MAX MsgID=%d", replyEventID, replyToMaxMsgID)
			} else {
				log.Printf("[Matrix -> MAX File Reply WARN] Target EventID=%s not found in message_mappings", replyEventID)
			}
		}

		var client *maxgo.Client
		if targetUser != nil && targetUser.MaxClient != nil && targetUser.MaxClient.IsConnected() {
			client = targetUser.MaxClient
		}
		if client == nil || !client.IsConnected() {
			sendEncryptedNotice(ctx, rID, "Ошибка: ваш клиент MAX не подключен к серверу.")
			return
		}

		mxcParsed, err := id.ParseContentURI(string(mediaURI))
		if err != nil {
			log.Printf("[Matrix -> MAX File ERROR] ParseContentURI failed: %v", err)
			sendEncryptedNotice(ctx, rID, fmt.Sprintf("Ошибка адреса файла: %v", err))
			return
		}
		fileBytes, err := as.BotIntent().DownloadBytes(ctx, mxcParsed)
		if err != nil {
			log.Printf("[Matrix -> MAX File ERROR] DownloadBytes failed: %v", err)
			sendEncryptedNotice(ctx, rID, fmt.Sprintf("Ошибка скачивания файла из Matrix: %v", err))
			return
		}
		if enc != nil {
			decryptedBytes, err := enc.Decrypt(fileBytes)
			if err == nil && len(decryptedBytes) > 0 {
				fileBytes = decryptedBytes
				log.Printf("[Matrix -> MAX File Decrypt] Decrypted E2EE file attachment successfully (%d bytes)", len(fileBytes))
			} else {
				log.Printf("[Matrix -> MAX File ERROR] Encrypted file decrypt failed")
				sendEncryptedNotice(ctx, rID, "Не удалось расшифровать вложение. Файл не отправлен в MAX.")
				return
			}
		}
		if isVoice {
			sendMatrixVoice(ctx, client, rID, eventID, chatID, replyToMaxMsgID, fileBytes, voiceWave)
			return
		}
		fileID, fileToken, err := client.UploadFile(ctx, fileBytes, fName)
		if err != nil {
			log.Printf("[Matrix -> MAX File ERROR] UploadFile failed: %v", err)
			sendEncryptedNotice(ctx, rID, fmt.Sprintf("Ошибка загрузки файла в MAX: %v", err))
			return
		}
		if fileToken != "" {
			sentFileTokens.Store(fileToken, true)
		}
		sentCID := client.NextCID()
		registerOutgoingCID(sentCID, eventID)
		_, err = client.SendFileMessageWithReplyCID(chatID, sentCID, fileID, fileToken, fName, replyToMaxMsgID)
		if err != nil {
			if err == maxgo.ErrUnconfirmed {
				sendEncryptedNotice(ctx, rID, deliveryText("unknown"))
			} else {
				rollbackOutgoingCID(sentCID)
				sendEncryptedNotice(ctx, rID, "Не удалось отправить вложение в MAX.")
			}
		} else {
			log.Printf("[Matrix -> MAX File SUCCESS] Sent file (id=%d, cid=%d, replyTo=%d) to MAX ChatID=%d!", fileID, sentCID, replyToMaxMsgID, chatID)
		}
	}(user, roomID, targetChatID, mediaURL, fileName, fileEnc, evtID, replyTargetEventID)
}
