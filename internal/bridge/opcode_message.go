package bridge

import (
	"context"
	"fmt"
	"html"
	"log"
	"strings"
	"time"

	"github.com/papaklim/mautrix-max/internal/cache"
	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/id"
)

type rawAttachment struct {
	Type          string
	ImageURL      string
	ImgWidth      int
	ImgHeight     int
	IsSticker     bool
	FileID        int64
	FileName      string
	FileSize      int
	FileItemType  string
	FileToken     string
	FileThumbURL  string
	FileVWidth    int
	FileVHeight   int
	FileVDuration int
	FileURL       string
	IsLocation    bool
	LocLat        float64
	LocLon        float64
}

type rawButton struct {
	Text string
	Type string
	URL  string
}

var buttonMsgUpdated = cache.NewTTLCache[int64, bool](10000, 24*time.Hour)

// Replayed history and pinned messages must never open new portals.
func handleOpcodeMessage(ctx context.Context, u *User, pkt *maxgo.Packet) {
	handleMaxMessage(ctx, u, pkt, false)
}

func handleMaxMessage(ctx context.Context, u *User, pkt *maxgo.Packet, live bool) {
	if u == nil {
		log.Printf("[handleOpcodeMessage] Packet received without user context, ignoring")
		return
	}
	payloadMap, ok := pkt.Payload.(map[string]interface{})
	if !ok {
		return
	}
	chatID := parseMaxInt64(payloadMap["chatId"])
	if AppConfig.Sync.ManualPortals && chatID == 0 {
		chatID = extractPacketChatID(pkt)
	}

	// Process attached chat object if present (new group or updated metadata).
	if chatMap, ok := payloadMap["chat"].(map[string]interface{}); ok && chatMap != nil {
		cID := processChatUpdate(ctx, u, chatMap)
		if AppConfig.Sync.ManualPortals {
			if status, _ := chatMap["status"].(string); status == "CLOSED" || status == "DELETED" || status == "LEFT" {
				return
			}
			if cID != 0 && chatID != 0 && cID != chatID && cID != -chatID {
				return
			}
		}
		if chatID == 0 || (cID < 0 && chatID > 0) {
			chatID = cID
		}
	}

	if AppConfig.Sync.ManualPortals {
		if chatID == 0 {
			chatID = getSavedMessagesChatIDForUser(u)
		}
		// Stop before profile resolution, media handling and control events.
		if u.GetPortalRoom(chatID) == "" {
			u.rememberUnbridgedChat(chatID)
			if !live || !AppConfig.Sync.AutoCreateDMsOnMessage || !u.canOpenIncomingDM(chatID, payloadMap) {
				return
			}
			if openIncomingDM(ctx, u, chatID) == "" {
				return
			}
		}
	}

	viewerID := int64(0)
	if u != nil && u.MaxViewerID != 0 {
		viewerID = u.MaxViewerID
	}

	var text string
	var senderID int64
	var imageURL string
	var imgWidth, imgHeight int
	var fileID int64
	var fileName string
	var fileSize int
	var msgID int64
	var isStickerMsg bool
	var fileItemType string = "REGULAR"
	var fileToken string
	var fileThumbURL string
	var fileVWidth, fileVHeight, fileVDuration int
	var recvCID int64
	var msgStatus string
	var isLocationMsg bool
	var locLat, locLon float64
	var parsedAttaches []rawAttachment
	var parsedButtons []rawButton
	var replyToMaxMsgID int64
	var replyToText string
	var replyToSenderID int64
	var fileURL string
	var msgTime int64
	var updateTime int64
	var isEdited bool
	var isControlNew, isControl bool
	var controlAddedUIDs []int64
	var controlRemovedUIDs []int64

	type embeddedReactionItem struct {
		Emoji         string
		IsOurReaction bool
	}
	var embeddedReactions []embeddedReactionItem
	var channelReactionStats []string

	forceFresh, _ := payloadMap["force_fresh"].(bool)

	var rawText string
	if msgMap, ok := payloadMap["message"].(map[string]interface{}); ok {
		if t, ok := msgMap["text"].(string); ok {
			rawText = t
		}
		var elements []interface{}
		if elList, ok := msgMap["elements"].([]interface{}); ok {
			elements = elList
		}
		senderID = parseMaxInt64(msgMap["sender"])
		msgID = parseMaxInt64(msgMap["id"])
		recvCID = parseMaxInt64(msgMap["cid"])
		msgTime = parseMaxInt64(msgMap["time"])
		if msgTime == 0 {
			msgTime = parseMaxInt64(msgMap["date"])
		}
		msgStatus = parseMaxString(msgMap["status"])
		updateTime = parseMaxInt64(msgMap["updateTime"])

		msgEvent, _ := msgMap["event"].(string)
		if msgEvent == "" {
			if ev, ok := payloadMap["event"].(string); ok {
				msgEvent = ev
			}
		}
		if msgEvent == "pin" {
			var pinnedMsgMap map[string]interface{}
			if pm, ok := msgMap["pinnedMessage"].(map[string]interface{}); ok && pm != nil {
				pinnedMsgMap = pm
			} else if contentMap, ok := msgMap["content"].(map[string]interface{}); ok && contentMap != nil {
				if pm, ok := contentMap["pinnedMessage"].(map[string]interface{}); ok && pm != nil {
					pinnedMsgMap = pm
				}
			}
			var pinID int64
			if pinnedMsgMap != nil {
				pinID = parseMaxInt64(pinnedMsgMap["id"])
			}
			if pinID == 0 {
				pinID = parseMaxInt64(msgMap["pinnedMessageId"])
			}
			log.Printf("[Pin Event Recv] ChatID=%d PinMsgID=%d", chatID, pinID)

			var pRoomID id.RoomID
			if u != nil {
				pRoomID = u.GetPortalRoom(chatID)
				if pRoomID == "" && chatID < 0 {
					pRoomID = u.GetPortalRoom(-chatID)
				}
			}
			if pRoomID != "" {
				if pinID != 0 {
					pinEvtID := getEventIDForMaxMsgID(pinID, pRoomID)
					if pinEvtID == "" && pinnedMsgMap != nil {
						pinEvtID = bridgeSingleMaxMessage(ctx, u, chatID, pRoomID, pinnedMsgMap)
					}
					if pinEvtID != "" {
						setRoomPinnedEvent(ctx, pRoomID, pinEvtID)
					}
				} else {
					clearRoomPinnedEvents(ctx, pRoomID)
				}
			}
		}

		if rInfo, ok := msgMap["reactionInfo"].(map[string]interface{}); ok {
			yourRxn := parseMaxString(rInfo["yourReaction"])
			if yourRxn != "" {
				embeddedReactions = append(embeddedReactions, embeddedReactionItem{
					Emoji:         yourRxn,
					IsOurReaction: true,
				})
			}
			if counters, ok := rInfo["counters"].([]interface{}); ok {
				seenEmojis := make(map[string]bool)
				if yourRxn != "" {
					seenEmojis[yourRxn] = true
				}
				for _, c := range counters {
					if cMap, ok := c.(map[string]interface{}); ok {
						if emojiStr := parseMaxString(cMap["reaction"]); emojiStr != "" {
							cnt := int(parseMaxInt64(cMap["count"]))
							if cnt > 0 {
								channelReactionStats = append(channelReactionStats, fmt.Sprintf("%s %d", emojiStr, cnt))
							}
							if !seenEmojis[emojiStr] {
								seenEmojis[emojiStr] = true
								embeddedReactions = append(embeddedReactions, embeddedReactionItem{
									Emoji:         emojiStr,
									IsOurReaction: false,
								})
							}
						}
					}
				}
			}
		} else if rList, ok := msgMap["reactions"].([]interface{}); ok {
			for _, r := range rList {
				if rMap, ok := r.(map[string]interface{}); ok {
					if emojiStr := parseMaxString(rMap["reaction"]); emojiStr != "" {
						embeddedReactions = append(embeddedReactions, embeddedReactionItem{
							Emoji:         emojiStr,
							IsOurReaction: false,
						})
					} else if idStr := parseMaxString(rMap["id"]); idStr != "" {
						embeddedReactions = append(embeddedReactions, embeddedReactionItem{
							Emoji:         idStr,
							IsOurReaction: false,
						})
					}
				} else if emojiStr, ok := r.(string); ok && emojiStr != "" {
					embeddedReactions = append(embeddedReactions, embeddedReactionItem{
						Emoji:         emojiStr,
						IsOurReaction: false,
					})
				}
			}
		}

		isEdited = msgStatus == "EDITED" || (updateTime > 0 && updateTime > msgTime)

		var isForwarded bool
		var forwardSenderID int64
		var forwardChatTitle string
		var forwardChatLink string
		var forwardChatID int64

		if link, ok := msgMap["link"].(map[string]interface{}); ok {
			linkType, _ := link["type"].(string)
			if linkType == "REPLY" {
				replyToMaxMsgID = parseMaxInt64(link["messageId"])
				if linkMsgMap, ok := link["message"].(map[string]interface{}); ok {
					if replyToMaxMsgID == 0 {
						replyToMaxMsgID = parseMaxInt64(linkMsgMap["id"])
					}
					replyToSenderID = parseMaxInt64(linkMsgMap["sender"])
					replyToText, _ = linkMsgMap["text"].(string)

					if replyToText == "" {
						if attaches, ok := linkMsgMap["attaches"].([]interface{}); ok && len(attaches) > 0 {
							for _, att := range attaches {
								if attMap, ok := att.(map[string]interface{}); ok {
									t, _ := attMap["_type"].(string)
									switch t {
									case "PHOTO":
										replyToText = "[Фотография]"
									case "STICKER":
										replyToText = "[Стикер]"
									case "FILE":
										if name, _ := attMap["name"].(string); name != "" {
											replyToText = "[Файл: " + name + "]"
										} else {
											replyToText = "[Файл]"
										}
									case "VIDEO":
										replyToText = "[Видео]"
									case "AUDIO", "VOICE":
										replyToText = "[Голосовое сообщение]"
									case "LOCATION":
										replyToText = "[Геолокация]"
									case "POLL":
										replyToText = "[Опрос]"
									case "CALL":
										replyToText = "[Звонок]"
									default:
										replyToText = "[Вложение]"
									}
									break
								}
							}
						}
					}
				}
			} else if linkType == "FORWARD" {
				isForwarded = true
				forwardSenderID = parseMaxInt64(link["sender"])
				forwardChatID = parseMaxInt64(link["chatId"])
				forwardChatLink = parseMaxString(link["chatLink"])
				if linkMsgMap, ok := link["message"].(map[string]interface{}); ok {
					if forwardSenderID == 0 {
						forwardSenderID = parseMaxInt64(linkMsgMap["sender"])
					}
					if rawText == "" {
						if fwdText, ok := linkMsgMap["text"].(string); ok && fwdText != "" {
							rawText = fwdText
						}
					}
				}
				if chatInfo, ok := link["chat"].(map[string]interface{}); ok {
					forwardChatTitle = parseMaxString(chatInfo["title"])
					if forwardChatTitle == "" {
						forwardChatTitle = parseMaxString(chatInfo["name"])
					}
					if forwardChatLink == "" {
						forwardChatLink = parseMaxString(chatInfo["link"])
					}
					if forwardChatLink == "" {
						forwardChatLink = parseMaxString(chatInfo["shortName"])
					}
				}
				if forwardChatLink != "" {
					forwardChatLink = strings.TrimPrefix(forwardChatLink, "@")
					if !strings.HasPrefix(forwardChatLink, "http://") && !strings.HasPrefix(forwardChatLink, "https://") {
						forwardChatLink = "https://max.ru/" + forwardChatLink
					}
				}
				if forwardChatTitle == "" {
					forwardChatTitle = parseMaxString(link["chatName"])
				}
				if forwardChatTitle == "" {
					forwardChatTitle = parseMaxString(link["chatTitle"])
				}
				if forwardChatTitle == "" && forwardChatID != 0 {
					forwardChatTitle = getContactTitleForUser(u, forwardChatID)
				}
			}
		}

		parsedAttaches = nil
		parsedButtons = nil
		attaches, _ := msgMap["attaches"].([]interface{})
		if len(attaches) == 0 && isForwarded {
			if link, ok := msgMap["link"].(map[string]interface{}); ok {
				if linkMsgMap, ok := link["message"].(map[string]interface{}); ok {
					if fwdAttaches, ok := linkMsgMap["attaches"].([]interface{}); ok && len(fwdAttaches) > 0 {
						attaches = fwdAttaches
					}
				}
			}
		}
		if len(attaches) > 0 {
			for _, att := range attaches {
				if attMap, ok := att.(map[string]interface{}); ok {
					t, _ := attMap["_type"].(string)
					var item rawAttachment
					item.Type = t
					if t == "PHOTO" {
						if u, _ := attMap["baseUrl"].(string); u != "" {
							item.ImageURL = u
						}
						if pTok, ok := attMap["photoToken"].(string); ok && pTok != "" {
							item.FileToken = pTok
						}
						item.ImgWidth = int(parseMaxInt64(attMap["width"]))
						item.ImgHeight = int(parseMaxInt64(attMap["height"]))
						parsedAttaches = append(parsedAttaches, item)
					} else if t == "STICKER" {
						item.IsSticker = true
						for _, k := range []string{"baseUrl", "url", "urlPNG", "previewUrl"} {
							if u, ok := attMap[k].(string); ok && u != "" {
								item.ImageURL = u
								break
							}
						}
						item.ImgWidth = int(parseMaxInt64(attMap["width"]))
						item.ImgHeight = int(parseMaxInt64(attMap["height"]))
						parsedAttaches = append(parsedAttaches, item)
					} else if t == "FILE" || t == "VIDEO" || t == "AUDIO" || t == "VOICE" {
						if t == "VIDEO" {
							item.FileItemType = "VIDEO"
						} else if t == "AUDIO" || t == "VOICE" {
							item.FileItemType = "VOICE"
						}
						if tok, ok := attMap["token"].(string); ok {
							item.FileToken = tok
						}
						if th, ok := attMap["thumbnail"].(string); ok {
							item.FileThumbURL = th
						}
						if u, ok := attMap["url"].(string); ok {
							item.FileURL = u
						}
						item.FileVWidth = int(parseMaxInt64(attMap["width"]))
						item.FileVHeight = int(parseMaxInt64(attMap["height"]))
						item.FileVDuration = int(parseMaxInt64(attMap["duration"]))

						if prevMap, ok := attMap["preview"].(map[string]interface{}); ok {
							if pType, ok := prevMap["_type"].(string); ok && pType == "VIDEO" {
								item.FileItemType = "VIDEO"
							}
							if item.FileThumbURL == "" {
								if th, ok := prevMap["thumbnail"].(string); ok && th != "" {
									item.FileThumbURL = th
								}
							}
							if item.FileVDuration == 0 {
								item.FileVDuration = int(parseMaxInt64(prevMap["duration"]))
							}
							if item.FileVWidth == 0 {
								item.FileVWidth = int(parseMaxInt64(prevMap["width"]))
							}
							if item.FileVHeight == 0 {
								item.FileVHeight = int(parseMaxInt64(prevMap["height"]))
							}
						}

						fVal := parseMaxInt64(attMap["fileId"])
						if fVal == 0 {
							fVal = parseMaxInt64(attMap["videoId"])
						}
						if fVal == 0 {
							fVal = parseMaxInt64(attMap["audioId"])
						}
						item.FileID = fVal

						if n, ok := attMap["name"].(string); ok && n != "" {
							item.FileName = n
						} else if t == "VIDEO" || item.FileItemType == "VIDEO" {
							item.FileName = "video.mp4"
						} else if t == "AUDIO" || t == "VOICE" {
							item.FileName = "Голосовое сообщение.ogg"
						} else {
							item.FileName = "file.dat"
						}

						lowerName := strings.ToLower(item.FileName)
						if strings.HasSuffix(lowerName, ".mp4") || strings.HasSuffix(lowerName, ".mov") ||
							strings.HasSuffix(lowerName, ".avi") || strings.HasSuffix(lowerName, ".mkv") ||
							strings.HasSuffix(lowerName, ".webm") {
							item.FileItemType = "VIDEO"
						}

						item.FileSize = int(parseMaxInt64(attMap["size"]))
						parsedAttaches = append(parsedAttaches, item)
					} else if t == "LOCATION" {
						item.IsLocation = true
						if lat, ok := attMap["latitude"].(float64); ok {
							item.LocLat = lat
						} else {
							item.LocLat = float64(parseMaxInt64(attMap["latitude"]))
						}
						if lon, ok := attMap["longitude"].(float64); ok {
							item.LocLon = lon
						} else {
							item.LocLon = float64(parseMaxInt64(attMap["longitude"]))
						}
						parsedAttaches = append(parsedAttaches, item)
					} else if t == "POLL" {
						qText := parseMaxString(attMap["title"])
						if qText == "" {
							qText = parseMaxString(attMap["question"])
						}

						optsList, okOpts := attMap["options"].([]interface{})
						if !okOpts {
							optsList, _ = attMap["answers"].([]interface{})
						}

						stateMap, _ := attMap["state"].(map[string]interface{})
						currentViewerID := viewerID
						if currentViewerID == 0 && u != nil {
							currentViewerID = u.MaxViewerID
						}

						text = formatCanonicalPollText(qText, optsList, stateMap, currentViewerID)

						pollID := parseMaxInt64(attMap["pollId"])
						if pollID != 0 && msgID != 0 {
							registerActivePoll(chatID, msgID, pollID, senderID, "")
						}
					} else if t == "CALL" {
						callType, _ := attMap["callType"].(string)
						if callType == "" {
							callType = "AUDIO"
						}
						hangupType, _ := attMap["hangupType"].(string)
						durationSec := parseMaxInt64(attMap["duration"])

						typeRu := "Аудио"
						if strings.ToUpper(callType) == "VIDEO" {
							typeRu = "Видео"
						}

						if hangupType == "CANCELED" || hangupType == "MISSED" || durationSec == 0 {
							text = fmt.Sprintf("<b>Пропущенный вызов</b><br/>%s", typeRu)
						} else {
							durStr := fmt.Sprintf("%d сек", durationSec)
							if durationSec >= 60 {
								durStr = fmt.Sprintf("%d мин %d сек", durationSec/60, durationSec%60)
							}
							text = fmt.Sprintf("<b>Звонок</b><br/>%s (длительность: %s)", typeRu, durStr)
						}
					} else if t == "CONTROL" {
						isControl = true
						evName, _ := attMap["event"].(string)
						cTitle, _ := attMap["title"].(string)
						if evName == "new" || evName == "add" {
							isControlNew = true
						}

						var targetUIDs []int64
						if uList, ok := attMap["userIds"].([]interface{}); ok {
							for _, uVal := range uList {
								if uid := parseMaxInt64(uVal); uid != 0 {
									targetUIDs = append(targetUIDs, uid)
								}
							}
						}

						senderTitle := ""
						if senderID > 0 {
							if sName, _ := resolveContactProfileForUser(ctx, u, senderID); sName != "" {
								senderTitle = sName
							} else {
								senderTitle = fmt.Sprintf("Пользователь %d", senderID)
							}
						}

						var targetNames []string
						for _, uid := range targetUIDs {
							var tName string
							if AppConfig.Sync.IsolateContacts {
								tName = u.privateContact(uid).name
							} else if AppConfig.Sync.useLazyGhosts() {
								tName, _ = lookupCachedOrDBContact(uid)
							} else {
								tName, _ = resolveContactProfileForUser(ctx, u, uid)
							}
							if tName != "" && !strings.HasPrefix(tName, "Пользователь ") {
								targetNames = append(targetNames, tName)
							} else {
								targetNames = append(targetNames, fmt.Sprintf("Пользователь %d", uid))
							}
						}
						targetNamesStr := strings.Join(targetNames, ", ")

						switch evName {
						case "add":
							controlAddedUIDs = append(controlAddedUIDs, targetUIDs...)
							if senderTitle != "" && targetNamesStr != "" {
								text = fmt.Sprintf("<i>%s добавил(-а) %s</i>", html.EscapeString(senderTitle), html.EscapeString(targetNamesStr))
							} else if targetNamesStr != "" {
								text = fmt.Sprintf("<i>Добавлен(-а) %s</i>", html.EscapeString(targetNamesStr))
							} else {
								text = "<i>Добавлен участник в чат</i>"
							}
						case "remove":
							controlRemovedUIDs = append(controlRemovedUIDs, targetUIDs...)
							if senderTitle != "" && targetNamesStr != "" {
								text = fmt.Sprintf("<i>%s удалил(-а) %s из чата</i>", html.EscapeString(senderTitle), html.EscapeString(targetNamesStr))
							} else if targetNamesStr != "" {
								text = fmt.Sprintf("<i>Удален(-а) %s из чата</i>", html.EscapeString(targetNamesStr))
							} else {
								text = "<i>Удален участник из чата</i>"
							}
						case "leave":
							controlRemovedUIDs = append(controlRemovedUIDs, targetUIDs...)
							if targetNamesStr != "" {
								text = fmt.Sprintf("<i>%s вышел(-а) из чата</i>", html.EscapeString(targetNamesStr))
							} else if senderTitle != "" {
								text = fmt.Sprintf("<i>%s вышел(-а) из чата</i>", html.EscapeString(senderTitle))
							} else {
								text = "<i>Участник покинул чат</i>"
							}
						case "new":
							if cTitle != "" {
								text = fmt.Sprintf("<i>Создан чат %q</i>", html.EscapeString(cTitle))
							} else {
								text = "<i>Создан чат</i>"
							}
						}
					} else if t == "INLINE_KEYBOARD" {
						if kbMap, ok := attMap["keyboard"].(map[string]interface{}); ok {
							if rows, ok := kbMap["buttons"].([]interface{}); ok {
								for _, row := range rows {
									if btnList, ok := row.([]interface{}); ok {
										for _, b := range btnList {
											if bMap, ok := b.(map[string]interface{}); ok {
												bText := parseMaxString(bMap["text"])
												bType := parseMaxString(bMap["type"])
												bURL := parseMaxString(bMap["url"])
												if bText != "" || bURL != "" {
													parsedButtons = append(parsedButtons, rawButton{
														Text: bText,
														Type: bType,
														URL:  bURL,
													})
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}

		if len(parsedAttaches) > 0 {
			first := parsedAttaches[0]
			imageURL = first.ImageURL
			imgWidth = first.ImgWidth
			imgHeight = first.ImgHeight
			isStickerMsg = first.IsSticker
			fileID = first.FileID
			fileName = first.FileName
			fileSize = first.FileSize
			fileItemType = first.FileItemType
			fileToken = first.FileToken
			fileThumbURL = first.FileThumbURL
			fileVWidth = first.FileVWidth
			fileVHeight = first.FileVHeight
			fileVDuration = first.FileVDuration
			fileURL = first.FileURL
			isLocationMsg = first.IsLocation
			locLat = first.LocLat
			locLon = first.LocLon
		}

		if rawText != "" {
			_, htmlFormatted := formatMaxText(rawText, elements)
			if htmlFormatted != "" {
				text = htmlFormatted
			} else {
				text = rawText
			}
		}

		if len(parsedButtons) > 0 {
			var btnHTMLs []string
			for _, btn := range parsedButtons {
				bURL := strings.TrimSpace(btn.URL)
				bText := strings.TrimSpace(btn.Text)
				if bURL != "" {
					if !strings.HasPrefix(bURL, "http://") && !strings.HasPrefix(bURL, "https://") {
						bURL = "https://" + bURL
					}
					if bText == "" {
						bText = bURL
					}
					btnHTMLs = append(btnHTMLs, fmt.Sprintf("<a href=\"%s\"><b>%s</b></a>", html.EscapeString(bURL), html.EscapeString(bText)))
				} else if bText != "" {
					btnHTMLs = append(btnHTMLs, fmt.Sprintf("<i>[%s]</i>", html.EscapeString(bText)))
				}
			}
			if len(btnHTMLs) > 0 {
				btnBlock := strings.Join(btnHTMLs, "<br/>")
				if text != "" {
					text = text + "<br/><br/>" + btnBlock
				} else {
					text = btnBlock
				}
			}
		}

		if isForwarded {
			fwdAuthor := ""
			isFromChannel := false

			// forwardSenderID is a UserID (not a ChatID), so call resolveContactProfile directly
			// instead of getContactTitleForUser (which XORs ChatID with MaxViewerID).
			if forwardSenderID > 0 {
				author, _ := resolveContactProfileForUser(ctx, u, forwardSenderID)
				if author != "" && !strings.HasPrefix(author, "Пользователь ") {
					fwdAuthor = author
				}
			}

			if fwdAuthor == "" {
				if forwardChatTitle != "" && !strings.HasPrefix(forwardChatTitle, "Чат ") && !strings.HasPrefix(forwardChatTitle, "Пользователь ") {
					fwdAuthor = forwardChatTitle
					isFromChannel = true
				} else if forwardChatID < 0 {
					chatName := getContactTitleForUser(u, forwardChatID)
					if chatName != "" && !strings.HasPrefix(chatName, "Чат ") {
						fwdAuthor = chatName
						isFromChannel = true
					}
				}
			}

			if fwdAuthor == "" && forwardSenderID > 0 {
				fwdAuthor = fmt.Sprintf("Пользователь %d", forwardSenderID)
			}

			if fwdAuthor == "" {
				if forwardChatTitle != "" {
					fwdAuthor = forwardChatTitle
				} else {
					fwdAuthor = "Неизвестный источник"
				}
			}

			headerHTML := ""
			if isFromChannel {
				if forwardChatLink != "" {
					headerHTML = fmt.Sprintf(`<i>Переслано из: <b><a href="%s">%s</a></b></i>`, html.EscapeString(forwardChatLink), html.EscapeString(fwdAuthor))
				} else {
					headerHTML = fmt.Sprintf("<i>Переслано из: <b>%s</b></i>", html.EscapeString(fwdAuthor))
				}
			} else {
				headerHTML = fmt.Sprintf("<i>Переслано: <b>%s</b></i>", html.EscapeString(fwdAuthor))
			}

			if text != "" {
				text = headerHTML + "<br/><br/>" + text
			} else {
				text = headerHTML
			}
		}
	}

	if msgStatus == "REMOVED" || msgStatus == "DELETED" {
		hasMedia := (fileID != 0 || imageURL != "" || isLocationMsg)
		handleIncomingMessageDeletion(ctx, u, chatID, senderID, msgID, recvCID, text, hasMedia, updateTime)
		return
	}

	myViewerID := viewerID
	if myViewerID == 0 && u != nil {
		myViewerID = u.MaxViewerID
	}

	var existingRoomID id.RoomID
	if u != nil {
		existingRoomID = u.GetPortalRoom(chatID)
	}

	isSentByUs := func() bool {
		// Messages from another MAX user were never sent by us from Matrix.
		if senderID != 0 && myViewerID != 0 && senderID != myViewerID {
			return false
		}
		if recvCID != 0 {
			if _, found := sentCIDs.Load(recvCID); found {
				return true
			}
		}
		if fileToken != "" {
			if _, found := sentPhotoTokens.Load(fileToken); found {
				return true
			}
			if _, found := sentFileTokens.Load(fileToken); found {
				return true
			}
		}
		// Check whether the message already exists in this specific Matrix room.
		if existingRoomID != "" && msgID != 0 && getEventIDForMaxMsgID(msgID, existingRoomID) != "" {
			return true
		}
		return false
	}()

	if isSentByUs && !isEdited {
		log.Printf("[MAX Recv Message DEDUP] CID=%d already sent by us in ChatID=%d — creating portal only", recvCID, chatID)
		if recvCID != 0 {
			if evtIDVal, ok := cidToEventID.LoadAndDelete(recvCID); ok {
				if evtID, ok := evtIDVal.(id.EventID); ok && msgID != 0 {
					storeMsgIDMapping(evtID, msgID, existingRoomID)
					log.Printf("[CID Mapped] Mapped Matrix EventID %s -> MAX MsgID %d (via cid %d) in room %s", evtID, msgID, recvCID, existingRoomID)
				}
			}
		}
	}

	if text != "" || len(parsedAttaches) > 0 || imageURL != "" || fileID != 0 || fileURL != "" || isLocationMsg || isSentByUs {
		if chatID > 0 && senderID > 0 && senderID != myViewerID {
			chatToUserID.Store(chatID, senderID)
			if u != nil {
				u.ChatToUserID.Store(chatID, senderID)
			}
			if _, hasTitle := getKnownContactTitleForUser(u, chatID); !hasTitle {
				// Synchronously resolve the peer's display name before creating the room and sending an invite.
				_, _ = resolveContactProfileForUser(ctx, u, senderID)
			}
		}

		title := getContactTitleForUser(u, chatID)
		cType := "DIALOG"
		if isSavedMessagesChatIDForUser(u, chatID) {
			title = SavedMessagesTitle
			cType = "SAVED"
		} else if isMaxSystemBotChatIDForUser(u, chatID) {
			title = MaxSystemBotTitle
			cType = "CHANNEL"
		} else if chatID < 0 {
			cType = "GROUP"
		}

		var existingRoomID id.RoomID
		var isIgnored bool
		if u != nil {
			u.mu.RLock()
			existingRoomID = u.PortalRooms[chatID]
			isIgnored = u.PortalIgnored[chatID]
			if pt, ok := u.PortalChatTypes[chatID]; ok && pt != "" {
				cType = pt
			}
			u.mu.RUnlock()
		}
		if cMap, ok := payloadMap["chat"].(map[string]interface{}); ok && cMap != nil {
			if t, ok := cMap["type"].(string); ok && t != "" {
				cType = t
			}
		}
		isChannel := (cType == "CHANNEL" || cType == "BROADCAST")

		// Recheck after resolving message metadata in case the user hid the room.
		if AppConfig.Sync.ManualPortals && (existingRoomID == "" || isIgnored) {
			return
		}
		if isSavedMessagesChatIDForUser(u, chatID) && existingRoomID == "" {
			existingRoomID = getOrCreatePortalRoom(ctx, as, u, chatID, title, cType, "")
			isIgnored = false
		}

		if isIgnored {
			if u != nil {
				u.mu.Lock()
				if title != "" && (u.PortalTitles[chatID] == "" || strings.HasPrefix(u.PortalTitles[chatID], "Chat ")) {
					u.PortalTitles[chatID] = title
				}
				if cType != "" && u.PortalChatTypes[chatID] == "" {
					u.PortalChatTypes[chatID] = cType
				}
				if msgID != 0 {
					if oldFirst := u.PortalFirstMsgID[chatID]; oldFirst == 0 || msgID < oldFirst {
						u.PortalFirstMsgID[chatID] = msgID
					}
					if msgID > u.PortalLastMsgID[chatID] {
						u.PortalLastMsgID[chatID] = msgID
					}
				}
				u.mu.Unlock()
				u.SavePortal(chatID)
			}

			log.Printf("[MAX Message Ignored] ChatID=%d (%s) is marked as Ignored. Stored lastMsgID=%d without inviting.", chatID, title, msgID)
			return
		}

		// Reuse existing portal room or auto-create one for new incoming dialogs/groups (unless ignored).
		// Public channels obey the CreateChannels setting.
		pRoomID := existingRoomID
		if pRoomID == "" {
			shouldAutoCreate := true
			if cType == "CHANNEL" && !AppConfig.Sync.CreateChannels {
				shouldAutoCreate = false
			}
			if isControlNew {
				shouldAutoCreate = true
			}
			if isSavedMessagesChatIDForUser(u, chatID) {
				shouldAutoCreate = true
			}

			if !shouldAutoCreate {
				log.Printf("[MAX Message] ChatID=%d (%s, type=%s) has no room and auto-creation is disabled in config. Stored lastMsgID=%d.",
					chatID, title, cType, msgID)
				if u != nil {
					u.mu.Lock()
					if title != "" && (u.PortalTitles[chatID] == "" || strings.HasPrefix(u.PortalTitles[chatID], "Chat ")) {
						u.PortalTitles[chatID] = title
					}
					if cType != "" && u.PortalChatTypes[chatID] == "" {
						u.PortalChatTypes[chatID] = cType
					}
					if msgID != 0 {
						if oldFirst := u.PortalFirstMsgID[chatID]; oldFirst == 0 || msgID < oldFirst {
							u.PortalFirstMsgID[chatID] = msgID
						}
						if msgID > u.PortalLastMsgID[chatID] {
							u.PortalLastMsgID[chatID] = msgID
						}
					}
					u.mu.Unlock()
					u.SavePortal(chatID)
				}
				return
			}

			pRoomID = getOrCreatePortalRoom(ctx, as, u, chatID, title, cType, "")
			if pRoomID != "" {
				var userMXID id.UserID
				if u != nil {
					userMXID = u.MXID
				}
				if userMXID != "" {
					_, _ = as.BotIntent().InviteUser(ctx, pRoomID, &mautrix.ReqInviteUser{UserID: userMXID})
				}
				var avURL string
				if u != nil {
					avURL = u.GetPortalAvatar(chatID)
				}
				if AppConfig.Bridge.AvatarBadge {
					go SetBadgedRoomAvatar(ctx, as, chatID, avURL, title, pRoomID)
				}
				var spaceID id.RoomID
				if u != nil {
					spaceID = u.GetSpaceRoom()
				}
				if spaceID != "" {
					ensureSpaceChild(ctx, spaceID, pRoomID, true)
				}
				var ctrlRoom id.RoomID
				if u != nil {
					ctrlRoom = u.GetControlRoom()
				}
				if ctrlRoom != "" {
					sendEncryptedNotice(ctx, ctrlRoom, fmt.Sprintf("Новое входящее сообщение в чате <b>«%s»</b>.<br/>Создана комната для диалога.", title))
				}
				// Backfill recent messages for the newly created dialog.
				if u != nil {
					go func(targetUser *User, cID int64) {
						bgCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
						defer cancel()
						_ = targetUser.RequestChatHistory(bgCtx, cID, 0, 0, 10, "")
					}(u, chatID)
				}
			}
		}

		if msgID != 0 {
			existingEvtID := getEventIDForMaxMsgID(msgID, pRoomID)
			if existingEvtID != "" && !isEdited {
				var shouldUpdate bool
				if oldText, ok := lastEditedTexts.Load(msgID); ok {
					if oldText != text && text != "" {
						shouldUpdate = true
					}
				} else if len(parsedButtons) > 0 {
					if _, alreadyUpdated := buttonMsgUpdated.LoadOrStore(msgID, true); !alreadyUpdated {
						shouldUpdate = true
					}
				}

				if !shouldUpdate {
					// Message already bridged and unmodified (echo/duplicate).
					if len(embeddedReactions) > 0 && pRoomID != "" && !isChannel {
						for _, item := range embeddedReactions {
							var rxnIntent *appservice.IntentAPI
							if item.IsOurReaction {
								var targetMXID id.UserID
								if u != nil {
									targetMXID = u.MXID
								}
								if targetMXID != "" {
									rxnIntent = as.Intent(targetMXID)
								}
							} else if cType == "GROUP" || chatID < 0 {
								rxnIntent = as.BotIntent()
							} else {
								rxnUserID := senderID
								if rxnUserID == 0 || isChannel {
									rxnUserID = chatID
								}
								rxnIntent = passiveRoomGhost(ctx, rxnUserID, pRoomID)
								if rxnIntent == nil {
									rxnIntent = as.BotIntent()
								}
							}
							syncReactionWithMatrix(ctx, pRoomID, existingEvtID, msgID, chatID, item.Emoji, rxnIntent, item.IsOurReaction)
						}
					}
					return
				}
				isEdited = true
			}
			lastEditedTexts.Store(msgID, text)

			roomMsgKey := fmt.Sprintf("%s_%d", pRoomID, msgID)
			if !isEdited {
				if _, loaded := processedMsgIDs.LoadOrStore(roomMsgKey, true); loaded {
					return
				}
			} else {
				processedMsgIDs.Store(roomMsgKey, true)
			}

			if u != nil {
				u.mu.Lock()
				if oldFirst := u.PortalFirstMsgID[chatID]; oldFirst == 0 || msgID < oldFirst {
					u.PortalFirstMsgID[chatID] = msgID
				}
				if msgID > u.PortalLastMsgID[chatID] {
					u.PortalLastMsgID[chatID] = msgID
				}
				u.mu.Unlock()
			}
		}

		if pRoomID != "" && (!isSentByUs || isEdited) {
			myViewerID := viewerID
			if myViewerID == 0 && u != nil {
				myViewerID = u.MaxViewerID
			}
			isSelfSender := (senderID != 0 && senderID == myViewerID)

			log.Printf("[MAX Recv Message SUCCESS] ChatID=%d, SenderID=%d, ViewerID=%d, IsSelf=%v, IsLoc=%v", chatID, senderID, myViewerID, isSelfSender, isLocationMsg)

			if !isSelfSender && senderID > 0 {
				recordContactActivity(senderID)
			}
			if !isChannel && chatID > 0 && pRoomID != "" {
				partnerID := senderID
				if isSelfSender {
					partnerID = 0
				}
				if AppConfig.Sync.IsolateContacts {
					if u.privatePortalAvatar(chatID) != "" {
						go checkAndUpdatePortalAvatar(ctx, as, u, chatID, partnerID, title, pRoomID)
					}
				} else if _, cached := ghostAvatars.Load(partnerID); cached || globalDB != nil || u.GetPortalAvatar(chatID) != "" || u.GetPortalAvatar(partnerID) != "" {
					go checkAndUpdatePortalAvatar(ctx, as, u, chatID, partnerID, title, pRoomID)
				}
			}

			effectiveTime := msgTime

			var deliveredEvtID id.EventID
			var sendIntent *appservice.IntentAPI
			if AppConfig.Bridge.Encryption.Require {
				sendIntent = as.BotIntent()
				if !isChannel && (isSelfSender || (chatID < 0 && senderID > 0)) {
					ctx = relayAuthor(ctx, u, senderID, isSelfSender)
				}
			} else if isSelfSender && !isChannel {
				var targetMXID id.UserID
				if u != nil {
					targetMXID = u.MXID
				}
				if targetMXID != "" {
					sendIntent = as.Intent(targetMXID)
					_ = sendIntent.EnsureJoined(ctx, pRoomID)
				}
			} else {
				ghostUserID := senderID
				if ghostUserID == 0 || isChannel {
					ghostUserID = chatID
				}
				if isControl && AppConfig.Sync.useLazyGhosts() {
					sendIntent = passiveRoomGhost(ctx, ghostUserID, pRoomID)
					if sendIntent == nil {
						sendIntent = as.BotIntent()
					}
				} else if chatID < 0 && !isChannel && ghostUserID > 0 && !u.reserveGroupSender(ctx, chatID, ghostUserID, pRoomID) {
					sendIntent = as.BotIntent()
					ctx = relayAuthor(ctx, u, senderID, false)
				} else {
					sendIntent = getGhostIntent(ctx, ghostUserID)
					ensureGhostInRoom(ctx, sendIntent, pRoomID)
				}
				if isChannel && chatID < 0 {
					ensureChannelPowerLevels(ctx, as, pRoomID, chatID)
				}
			}

			if isChannel && len(parsedAttaches) > 1 {
				// For channels, send a single cover image and append the original post link to the caption.
				linkURL := ""
				if chatID != 0 && msgID != 0 {
					linkURL = fmt.Sprintf("https://web.max.ru/%d/%d", chatID, msgID)
				} else if chatID != 0 {
					linkURL = fmt.Sprintf("https://web.max.ru/%d", chatID)
				}
				note := ""
				if linkURL != "" {
					note = fmt.Sprintf(`<i>(Еще медиа в приложении <a href="%s">MAX</a>)</i>`, linkURL)
				} else {
					note = `<i>(Еще медиа в приложении MAX)</i>`
				}
				if text != "" {
					text = text + "<br/><br/>" + note
				} else {
					text = note
				}
				parsedAttaches = parsedAttaches[:1]
			}

			if !isEdited && !isChannel && len(parsedAttaches) > 1 {
				// In DMs and groups, send album items sequentially and attach caption/reply to the last item.
				for i, att := range parsedAttaches {
					itemText := ""
					itemReplyMsgID := int64(0)
					itemReplyText := ""
					itemReplySender := int64(0)

					if i == len(parsedAttaches)-1 {
						itemText = text
						itemReplyMsgID = replyToMaxMsgID
						itemReplyText = replyToText
						itemReplySender = replyToSenderID
					}

					var itemEvtID id.EventID
					if att.Type == "PHOTO" || att.Type == "STICKER" {
						itemEvtID = handleIncomingMAXPhoto(ctx, pRoomID, att.ImageURL, att.ImgWidth, att.ImgHeight, att.IsSticker, msgID, itemText, itemReplyMsgID, itemReplyText, itemReplySender, sendIntent, effectiveTime, forceFresh)
					} else if att.Type == "FILE" || att.Type == "VIDEO" || att.Type == "VOICE" {
						itemThumb := att.FileThumbURL
						if itemThumb == "" && att.ImageURL != "" {
							itemThumb = att.ImageURL
						}
						itemEvtID = handleIncomingMAXFile(ctx, pRoomID, att.FileID, chatID, msgID, att.FileName, att.FileSize, att.FileItemType, att.FileToken, itemThumb, att.FileVWidth, att.FileVHeight, att.FileVDuration, att.FileURL, itemReplyMsgID, itemReplyText, itemReplySender, itemText, sendIntent, effectiveTime, forceFresh, isChannel)
					} else if att.Type == "LOCATION" {
						handleIncomingMAXLocation(ctx, pRoomID, att.LocLat, att.LocLon, msgID, sendIntent, effectiveTime)
					}

					if itemEvtID != "" {
						deliveredEvtID = itemEvtID
						storeMsgIDMapping(itemEvtID, msgID, pRoomID)
					}
				}
			} else {
				deliveredEvtID = deliverMessageToMatrix(ctx, pRoomID, chatID, senderID, msgID, recvCID,
					text, imageURL, imgWidth, imgHeight, isStickerMsg,
					fileID, fileName, fileSize, fileItemType, fileToken, fileThumbURL,
					fileVWidth, fileVHeight, fileVDuration, fileURL,
					isLocationMsg, locLat, locLon,
					replyToMaxMsgID, replyToText, replyToSenderID,
					msgStatus, updateTime, forceFresh, effectiveTime,
					isChannel, sendIntent)
			}

			if deliveredEvtID == "" && msgID != 0 {
				deliveredEvtID = getEventIDForMaxMsgID(msgID, pRoomID)
			}

			if deliveredEvtID != "" && chatID != 0 && u != nil {
				u.mu.Lock()
				u.PortalLastEvent[chatID] = deliveredEvtID
				u.mu.Unlock()
			}

			if deliveredEvtID != "" && msgID != 0 {
				if pVal, ok := lastChatPinnedMsgID.Load(chatID); ok && pVal == msgID {
					setRoomPinnedEvent(ctx, pRoomID, deliveredEvtID)
				}
			}

			if len(controlAddedUIDs) > 0 && pRoomID != "" && !AppConfig.Sync.useLazyGhosts() {
				for _, addUID := range controlAddedUIDs {
					if addUID != 0 && addUID != myViewerID {
						go func(targetUID int64, roomID id.RoomID) {
							bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
							defer cancel()
							ghost := getGhostIntent(bgCtx, targetUID)
							if ghost != nil && roomID != "" {
								ensureGhostInRoom(bgCtx, ghost, roomID)
							}
						}(addUID, pRoomID)
					}
				}
			}
			if len(controlRemovedUIDs) > 0 && pRoomID != "" {
				for _, remUID := range controlRemovedUIDs {
					if remUID != 0 && remUID != myViewerID && (!AppConfig.Sync.useLazyGhosts() || cachedGhost(remUID) != nil) {
						go func(targetUID int64, roomID id.RoomID) {
							bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
							defer cancel()
							ghost := passiveRoomGhost(bgCtx, targetUID, roomID)
							if ghost != nil && roomID != "" {
								_, _ = ghost.LeaveRoom(bgCtx, roomID)
							}
						}(remUID, pRoomID)
					}
				}
			}

			if deliveredEvtID != "" && len(embeddedReactions) > 0 && !isChannel {
				for _, item := range embeddedReactions {
					var rxnIntent *appservice.IntentAPI
					if item.IsOurReaction {
						var targetMXID id.UserID
						if u != nil {
							targetMXID = u.MXID
						}
						if targetMXID != "" {
							rxnIntent = as.Intent(targetMXID)
						}
					} else if cType == "GROUP" || chatID < 0 {
						rxnIntent = as.BotIntent()
					} else {
						rxnUserID := senderID
						if rxnUserID == 0 {
							rxnUserID = chatID
						}
						rxnIntent = passiveRoomGhost(ctx, rxnUserID, pRoomID)
						if rxnIntent == nil {
							rxnIntent = as.BotIntent()
						}
					}
					syncReactionWithMatrix(ctx, pRoomID, deliveredEvtID, msgID, chatID, item.Emoji, rxnIntent, item.IsOurReaction)
				}
			}
		}
	}
}

// deliverMessageToMatrix sends a parsed MAX message to Matrix via senderIntent.
func deliverMessageToMatrix(ctx context.Context, pRoomID id.RoomID, chatID, senderID, msgID, recvCID int64,
	text, imageURL string, imgWidth, imgHeight int, isStickerMsg bool,
	fileID int64, fileName string, fileSize int, fileItemType, fileToken, fileThumbURL string,
	fileVWidth, fileVHeight, fileVDuration int, fileURL string,
	isLocationMsg bool, locLat, locLon float64,
	replyToMaxMsgID int64, replyToText string, replyToSenderID int64,
	msgStatus string, updateTime int64, forceFresh bool, msgTime int64,
	isChannel bool, intent *appservice.IntentAPI) id.EventID {

	var evtID id.EventID
	isEdited := msgStatus == "EDITED" || (updateTime > 0 && updateTime > msgTime)
	if isEdited && msgID != 0 {
		existingEvtID := getEventIDForMaxMsgID(msgID, pRoomID)
		if existingEvtID != "" {
			editEvtID := sendGhostE2EEEdit(ctx, pRoomID, existingEvtID, text, intent, msgTime)
			if editEvtID != "" {
				return editEvtID
			}
		}
	}

	if fileID != 0 || fileURL != "" {
		// Reuse imageURL as video poster thumbnail when fileThumbURL is empty.
		if fileThumbURL == "" && imageURL != "" {
			fileThumbURL = imageURL
			if fileVWidth == 0 {
				fileVWidth = imgWidth
			}
			if fileVHeight == 0 {
				fileVHeight = imgHeight
			}
		}
		evtID = handleIncomingMAXFile(ctx, pRoomID, fileID, chatID, msgID, fileName, fileSize, fileItemType, fileToken, fileThumbURL, fileVWidth, fileVHeight, fileVDuration, fileURL, replyToMaxMsgID, replyToText, replyToSenderID, text, intent, msgTime, forceFresh, isChannel)
		if evtID == "" && text != "" {
			evtID = sendNewOrReplyMessage(ctx, pRoomID, msgID, text, replyToMaxMsgID, replyToText, replyToSenderID, msgTime, intent)
		}
	} else if imageURL != "" {
		evtID = handleIncomingMAXPhoto(ctx, pRoomID, imageURL, imgWidth, imgHeight, isStickerMsg, msgID, text, replyToMaxMsgID, replyToText, replyToSenderID, intent, msgTime, forceFresh)
	} else if isLocationMsg {
		handleIncomingMAXLocation(ctx, pRoomID, locLat, locLon, msgID, intent, msgTime)
	} else {
		evtID = sendNewOrReplyMessage(ctx, pRoomID, msgID, text, replyToMaxMsgID, replyToText, replyToSenderID, msgTime, intent)
	}
	return evtID
}

// sendNewOrReplyMessage sends a standalone message or a reply event.
func sendNewOrReplyMessage(ctx context.Context, pRoomID id.RoomID, msgID int64,
	text string, replyToMaxMsgID int64, replyToText string, replyToSenderID int64,
	msgTime int64, intent *appservice.IntentAPI) id.EventID {

	if replyToMaxMsgID != 0 {
		targetEvtID := getEventIDForMaxMsgID(replyToMaxMsgID, pRoomID)
		var repliedSenderMXID string
		if intent != nil && intent.UserID != "" {
			repliedSenderMXID = string(intent.UserID)
		} else if u := findUserByRoomID(pRoomID); u != nil {
			repliedSenderMXID = string(u.MXID)
		}
		repliedSenderName := "Я"
		if replyToSenderID != 0 {
			repliedSenderMXID = string(getGhostMXID(replyToSenderID))
			if replyToSenderID > 0 {
				repliedSenderName, _ = resolveContactProfileForUser(ctx, findUserByRoomID(pRoomID), replyToSenderID)
			}
			if repliedSenderName == "" {
				repliedSenderName = fmt.Sprintf("Пользователь %d", replyToSenderID)
			}
		}
		msgEvtID := sendGhostE2EEReply(ctx, pRoomID, targetEvtID, repliedSenderMXID, repliedSenderName, replyToText, text, intent, msgTime)
		if msgEvtID != "" && msgID != 0 {
			storeMsgIDMapping(msgEvtID, msgID, pRoomID)
		}
		return msgEvtID
	} else {
		msgEvtID := sendGhostE2EEMessage(ctx, pRoomID, text, intent, msgTime)
		if msgEvtID != "" && msgID != 0 {
			storeMsgIDMapping(msgEvtID, msgID, pRoomID)
		}
		return msgEvtID
	}
}

// handleIncomingMessageDeletion handles message deletions from MAX.
// When PreserveDeletedMessages is enabled, text messages are edited with strikethrough and media
// attachments receive a deletion reply notice; otherwise RedactEvent is called.
func handleIncomingMessageDeletion(ctx context.Context, u *User, chatID, senderID, msgID, recvCID int64, text string, hasMedia bool, updateTime int64) {
	log.Printf("[MAX -> Matrix] Message msgID=%d (CID=%d) was REMOVED in MAX ChatID=%d (hasMedia=%t, textLen=%d)", msgID, recvCID, chatID, hasMedia, len(text))
	unregisterActivePoll(msgID)
	var pRoomID id.RoomID
	if u != nil {
		pRoomID = u.GetPortalRoom(chatID)
	}
	if pRoomID == "" {
		return
	}
	evtID := getEventIDForMaxMsgID(msgID, pRoomID)
	if evtID == "" && recvCID != 0 {
		if evtIDVal, ok := cidToEventID.Load(recvCID); ok {
			evtID = evtIDVal.(id.EventID)
		}
	}
	if evtID != "" && pRoomID != "" {
		myViewerID := int64(0)
		if u != nil && u.MaxViewerID != 0 {
			myViewerID = u.MaxViewerID
		}
		isSelfSender := (senderID != 0 && senderID == myViewerID)

		var senderIntent *appservice.IntentAPI
		var senderMXID string
		if isSelfSender {
			var targetMXID id.UserID
			if u != nil {
				targetMXID = u.MXID
			}
			if targetMXID != "" {
				senderIntent = as.Intent(targetMXID)
				senderMXID = string(targetMXID)
			}
		} else {
			ghostUserID := senderID
			if ghostUserID == 0 {
				ghostUserID = chatID
			}
			if ghostUserID != 0 {
				if ghost := passiveRoomGhost(ctx, ghostUserID, pRoomID); ghost != nil {
					ensureGhostInRoom(ctx, ghost, pRoomID)
					senderIntent = ghost
					senderMXID = string(ghost.UserID)
				}
			}
		}
		if senderIntent == nil {
			senderIntent = as.BotIntent()
			senderMXID = string(as.BotIntent().UserID)
		}

		if AppConfig.Bridge.PreserveDeletedMessages {
			editTS := updateTime
			if editTS <= 0 {
				editTS = time.Now().UnixMilli()
			}
			if hasMedia {
				// Keep the media attachment intact and post a deletion notice reply.
				noticeText := "<i>(удалено автором в MAX)</i>"
				senderName := ""
				if senderID != 0 {
					if nameVal, ok := ghostDisplayNames.Load(senderID); ok {
						senderName = nameVal.(string)
					}
				}
				replyEvtID := sendGhostE2EEReply(ctx, pRoomID, evtID, senderMXID, senderName, "", noticeText, senderIntent, editTS)
				if replyEvtID != "" {
					log.Printf("[MAX -> Matrix Preserve Media SUCCESS] Preserved media %s (maxMsgID=%d) and sent notice %s in room %s", evtID, msgID, replyEvtID, pRoomID)
					return
				}
			} else {
				// Strike through the original text and append a deletion note.
				var editedHTML string
				cleanText := strings.TrimSpace(text)
				if cleanText != "" {
					if strings.Contains(cleanText, "<") && strings.Contains(cleanText, ">") {
						editedHTML = fmt.Sprintf("<del>%s</del><br/><em>(удалено автором в MAX)</em>", cleanText)
					} else {
						editedHTML = fmt.Sprintf("<del>%s</del><br/><em>(удалено автором в MAX)</em>", html.EscapeString(cleanText))
					}
				} else {
					editedHTML = "<em>(сообщение удалено автором в MAX)</em>"
				}
				editEvtID := sendGhostE2EEEdit(ctx, pRoomID, evtID, editedHTML, senderIntent, editTS)
				if editEvtID != "" {
					log.Printf("[MAX -> Matrix Preserve SUCCESS] Preserved deleted message %s (maxMsgID=%d) via edit in room %s", evtID, msgID, pRoomID)
					return
				}
			}
		}

		// Fall back to standard RedactEvent when preservation is disabled or edit/reply fails.
		_, err := senderIntent.RedactEvent(ctx, pRoomID, evtID)
		if err != nil {
			log.Printf("[MAX -> Matrix Redact ERROR] Failed to redact event %s in room %s: %v", evtID, pRoomID, err)
			_, _ = as.BotIntent().RedactEvent(ctx, pRoomID, evtID)
		} else {
			log.Printf("[MAX -> Matrix Redact SUCCESS] Redacted event %s (maxMsgID=%d) in room %s via %s", evtID, msgID, pRoomID, senderIntent.UserID)
		}
	} else {
		log.Printf("[MAX -> Matrix Redact SKIP] Could not find Matrix eventID or roomID for REMOVED msgID=%d (evtID=%s, roomID=%s)", msgID, evtID, pRoomID)
	}
}
