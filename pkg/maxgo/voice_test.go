package maxgo

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestVoiceUploadResponse(t *testing.T) {
	for _, raw := range []string{"", "OK", `{"error_code":0}`, `{"error_code":"0"}`, `{}`} {
		if err := checkVoiceUploadResponse([]byte(raw)); err != nil {
			t.Errorf("%q: %v", raw, err)
		}
	}
	for _, raw := range []string{"<html>", `{"error_code":"1","error_data":"AUDIO_VALIDATION_FAILED"}`, `{"error":{"code":3}}`, `{"errorCode":12}`} {
		if err := checkVoiceUploadResponse([]byte(raw)); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}

func TestVoiceUploadAndSend(t *testing.T) {
	for _, scenario := range []string{"success", "short clip", "not ready", "rejected", "lost ack", "bad upload"} {
		t.Run(scenario, func(t *testing.T) {
			duration, wantDuration := 1700, "1700"
			if scenario == "short clip" {
				duration, wantDuration = 520, "1000"
			}
			ogg := []byte("OggS-test-recording")
			upload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "POST" || r.Header.Get("Content-Range") != fmt.Sprintf("bytes 0-%d/%d", len(ogg)-1, len(ogg)) || r.Header.Get("Content-Disposition") != "attachment; filename=voice.ogg" || r.Header.Get("Content-Type") != "application/octet-stream" || !bytes.Equal(data, ogg) {
					t.Error("wrong direct audio upload")
				}
				if scenario == "bad upload" {
					fmt.Fprint(w, `{"error_code":"1","error_data":"AUDIO_VALIDATION_FAILED"}`)
					return
				}
				fmt.Fprint(w, `{"error_code":0}`)
			}))
			defer upload.Close()
			var sent atomic.Int32
			srv := newMockMaxWSServer(t, nil)
			srv.handler = func(conn *websocket.Conn, p *Packet) {
				cmd := uint8(1)
				result := map[string]any{"ok": true}
				switch p.Opcode {
				case OpcodeInit, OpcodeLoginToken:
				case OpcodeGetVideoUploadURL:
					args := p.Payload.(map[string]any)
					if fmt.Sprint(args["type"]) != "2" || fmt.Sprint(args["uploaderType"]) != "1" {
						t.Errorf("bad voice slot %v", args)
					}
					result = map[string]any{"info": []any{map[string]any{"videoId": NewMaxID(777), "token": "voice-token", "url": upload.URL}}}
				case OpcodeSendMessage:
					n := sent.Add(1)
					payload := p.Payload.(map[string]any)
					msg := payload["message"].(map[string]any)
					att := msg["attaches"].([]any)[0].(map[string]any)
					if parseExtInt64(payload["chatId"]) != 55 || parseExtInt64(msg["cid"]) != 99 || parseExtInt64(msg["link"].(map[string]any)["messageId"]) != 123 || att["_type"] != "AUDIO" || parseExtInt64(att["audioId"]) != 777 || att["token"] != "voice-token" || att["fileId"] != nil || att["videoId"] != nil || fmt.Sprint(att["duration"]) != wantDuration || len(att["wave"].([]byte)) != 80 {
						t.Errorf("bad voice payload %v", payload)
					}
					switch scenario {
					case "not ready":
						if n == 1 {
							_ = srv.sendPacket(conn, 0, 0, 136, map[string]any{"audioId": NewMaxID(777), "videoId": NewMaxID(222)})
							cmd = 3
							result = map[string]any{"error": "errors.process.attachment.video.not.ready", "localizedMessage": "wait"}
						}
					case "rejected":
						cmd = 3
						result = map[string]any{"error": "not.found"}
					case "lost ack":
						return
					}
				default:
					return
				}
				_ = srv.sendPacket(conn, cmd, p.Seq, p.Opcode, result)
			}
			client := NewClient(srv.wsURL, "")
			client.SetAuth("tok", 10)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err := client.Connect(ctx); err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			uploadRef, err := client.UploadVoice(ctx, ogg)
			if scenario == "bad upload" {
				if err == nil || uploadRef.audioID != 0 || sent.Load() != 0 {
					t.Fatal("did not reject validation error")
				}
				return
			}
			if err != nil || uploadRef.audioID != 777 {
				t.Fatalf("voice slot: %v %v", uploadRef.audioID, err)
			}
			if scenario == "lost ack" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 250*time.Millisecond)
				defer stop()
			}
			err = client.SendVoiceWithReplyCID(ctx, 55, 99, uploadRef, duration, bytes.Repeat([]byte{127}, 80), 123)
			want := int32(1)
			if scenario == "not ready" {
				want = 2
			}
			if (err != nil) != (scenario == "rejected" || scenario == "lost ack") || sent.Load() != want {
				t.Fatalf("got %d sends, err %v", sent.Load(), err)
			}
		})
	}
}
