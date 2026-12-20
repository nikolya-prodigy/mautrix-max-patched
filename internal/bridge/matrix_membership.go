package bridge

import (
	"context"
	"fmt"
	"log"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
)

func isInviteEvent(evt *event.Event, botMXID string) bool {
	if evt.Type.Type != "m.room.member" && evt.Type.Type != event.StateMember.Type {
		return false
	}
	stateKey := evt.GetStateKey()
	if stateKey == "" && evt.Content.Raw != nil {
		if sk, ok := evt.Content.Raw["state_key"].(string); ok {
			stateKey = sk
		}
	}
	if stateKey != botMXID && stateKey != string(as.BotMXID()) {
		return false
	}
	membership := ""
	if mem := evt.Content.AsMember(); mem != nil {
		membership = string(mem.Membership)
	}
	if membership == "" && evt.Content.Raw != nil {
		if m, ok := evt.Content.Raw["membership"].(string); ok {
			membership = m
		}
	}
	return membership == "invite"
}

// handleMatrixMembership handles invites, joins, leaves, and bans for the bridge bot and users.
// Returns true if the event was a membership event and was processed.
func handleMatrixMembership(ctx context.Context, evt *event.Event) bool {
	botMXID := string(as.BotMXID())

	if isInviteEvent(evt, botMXID) {
		log.Printf("[Bot Auto-Join LIVE] Auto-joining room %s upon invite event from %s!", evt.RoomID, evt.Sender)
		_ = as.BotIntent().EnsureJoined(ctx, evt.RoomID)

		if !HasPermission(evt.Sender, PermissionUser) {
			sendEncryptedNotice(ctx, evt.RoomID, "<b>Доступ запрещен</b>: у вашего аккаунта нет прав на использование моста.")
			return true
		}

		user := globalUserManager.GetUserByMXID(evt.Sender, true)
		if user != nil {
			membersResp, errMem := as.BotIntent().JoinedMembers(ctx, evt.RoomID)
			isDirectChat := false
			if errMem == nil && membersResp != nil {
				if len(membersResp.Joined) <= 2 {
					_, userInRoom := membersResp.Joined[evt.Sender]
					_, botInRoom := membersResp.Joined[as.BotMXID()]
					if userInRoom && botInRoom {
						isDirectChat = true
					}
				}
			}

			if isDirectChat {
				shouldUpdatePrimary := false
				user.mu.Lock()
				if user.ControlRoomID == "" {
					shouldUpdatePrimary = true
				} else if user.ControlRoomID != evt.RoomID {
					curEncrypted := isRoomEncrypted(ctx, evt.RoomID)
					oldEncrypted := isRoomEncrypted(ctx, user.ControlRoomID)
					if curEncrypted && !oldEncrypted {
						log.Printf("[Control Room Upgrade] Upgrading user %s ControlRoomID from unencrypted %s to encrypted %s upon invite", user.MXID, user.ControlRoomID, evt.RoomID)
						shouldUpdatePrimary = true
					}
				}
				if shouldUpdatePrimary {
					user.ControlRoomID = evt.RoomID
				}
				isAuthed := user.IsAuthed
				user.mu.Unlock()

				if shouldUpdatePrimary {
					_ = user.SaveToDB()
				}
				go disableCallsInRoom(context.Background(), evt.RoomID, evt.Sender)

				var welcomeHTML string
				if isAuthed {
					welcomeHTML = fmt.Sprintf("<b>%s</b><br/><br/>", BotDisplayName) +
						"Вы успешно авторизованы в MAX.<br/><br/>" +
						"<b>Управление чатами:</b><br/>" +
						"• <code>чаты</code> — список всех доступных чатов и каналов из MAX<br/>" +
						"• <code>создать &lt;номер&gt;</code> — создать комнату для выбранного чата (например: <code>создать 1</code> или <code>создать 1-5</code>)<br/>" +
						"• <code>диалог &lt;ID | @max_...&gt;</code> — открыть личный чат по ID пользователя MAX или госта<br/>" +
						"• <code>статус</code> — проверить статус подключения к MAX<br/>" +
						"• <code>помощь</code> — полный список всех возможностей<br/><br/>" +
						"<b>Безопасность:</b><br/>" +
						"• <code>верификация</code> — подтвердить ключи устройства (убирает значки предупреждений в Element)"
				} else {
					welcomeHTML = fmt.Sprintf("<b>%s</b><br/><br/>", BotDisplayName) +
						"<b>1. Авторизация и регистрация в MAX:</b><br/>" +
						"• <code>вход &lt;+7XXXXXXXXXX&gt;</code> — вход в существующий аккаунт<br/>" +
						"• <code>регистрация &lt;+7XXXXXXXXXX&gt;</code> — зарегистрировать новый аккаунт<br/>" +
						"• <code>код &lt;123456&gt;</code> — подтвердить вход/регистрацию кодом из SMS/MAX<br/>" +
						"• <code>имя &lt;Имя&gt; [Фамилия]</code> — указать имя при регистрации<br/>" +
						"• Отправка фото — установить фото профиля при регистрации (или команда <code>пропустить</code>)<br/><br/>" +
						"<b>2. Управление чатами:</b><br/>" +
						"• <code>чаты</code> — список всех доступных чатов и каналов из MAX<br/>" +
						"• <code>создать &lt;номер&gt;</code> — создать комнату для выбранного чата (например: <code>создать 1</code>)<br/>" +
						"• <code>диалог &lt;ID | @max_...&gt;</code> — открыть личный чат по ID пользователя MAX или госта<br/>" +
						"• <code>статус</code> — проверить статус подключения к MAX<br/>" +
						"• <code>помощь</code> — полный список всех возможностей<br/><br/>" +
						"<b>3. Безопасность:</b><br/>" +
						"• <code>верификация</code> — подтвердить ключи устройства вручную"
				}
				sendEncryptedNotice(ctx, evt.RoomID, welcomeHTML)

				if isRoomEncrypted(ctx, evt.RoomID) {
					go func(rID id.RoomID, uID id.UserID) {
						time.Sleep(2 * time.Second)
						maybePromptVerificationForUser(context.Background(), rID, uID)
					}(evt.RoomID, evt.Sender)
				}
				return true
			} else {
				memberCount := 0
				if membersResp != nil {
					memberCount = len(membersResp.Joined)
				}
				log.Printf("[Bot Joined Group] Bot was invited to group room %s by %s (members=%d). Not setting as ControlRoomID.", evt.RoomID, evt.Sender, memberCount)
				sendEncryptedNotice(ctx, evt.RoomID, fmt.Sprintf("<b>%s подключен к групповой комнате.</b>", BotDisplayName))
				return true
			}
		}
		return true
	}

	if evt.Type.Type == "m.room.member" || evt.Type.Type == event.StateMember.Type {
		stateKey := evt.GetStateKey()
		if stateKey == "" && evt.Content.Raw != nil {
			if sk, ok := evt.Content.Raw["state_key"].(string); ok {
				stateKey = sk
			}
		}
		if mem := evt.Content.AsMember(); mem != nil {
			if AppConfig.Sync.ManualPortals {
				switch mem.Membership {
				case event.MembershipLeave, event.MembershipBan:
					// The state key is the affected member. The sender may be
					// someone else removing a guest from their own portal.
					handleManualLeave(ctx, evt.RoomID, id.UserID(stateKey))
					return true
				case event.MembershipInvite:
					// Inviting a ghost into a linked group must not add
					// someone to the real MAX group.
					if parseGhostTargetID(id.UserID(stateKey)) > 0 {
						if u := globalUserManager.GetUserByMXID(evt.Sender, false); u == nil || u.GetChatIDByRoomID(evt.RoomID) != 0 {
							return true
						}
					}
				}
			}
			if mem.Membership == event.MembershipInvite {
				targetMaxUID := parseGhostTargetID(id.UserID(stateKey))
				if targetMaxUID > 0 {
					user := globalUserManager.GetUserByMXID(evt.Sender, false)
					if user == nil {
						log.Printf("[Matrix Membership] User %s not found in UserManager, ignoring invite", evt.Sender)
						return true
					}
					targetChatID := user.GetChatIDByRoomID(evt.RoomID)
					if targetChatID < 0 {
						go func(u *User, groupID int64, ghostUID int64, roomID id.RoomID, ghostMXID id.UserID) {
							var client *maxgo.Client
							if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
								client = u.MaxClient
							}
							if client == nil || !client.IsConnected() {
								sendEncryptedNotice(context.Background(), roomID, "Ошибка: ваш клиент MAX не подключен к сети.")
								return
							}
							err := client.AddChatMembers(context.Background(), groupID, []int64{ghostUID})
							if err != nil {
								log.Printf("[Matrix -> MAX AddMember ERROR] Group=%d UID=%d: %v", groupID, ghostUID, err)
								sendEncryptedNotice(context.Background(), roomID, fmt.Sprintf("Ошибка добавления пользователя %d в MAX: %v", ghostUID, err))
							} else {
								log.Printf("[Matrix -> MAX AddMember SUCCESS] Added UID=%d to Group=%d in MAX", ghostUID, groupID)
								sendEncryptedNotice(context.Background(), roomID, fmt.Sprintf("Пользователь MAX %d добавлен в группу.", ghostUID))
							}
							ghostIntent := as.Intent(ghostMXID)
							_ = ghostIntent.EnsureJoined(context.Background(), roomID)
						}(user, targetChatID, targetMaxUID, evt.RoomID, id.UserID(stateKey))
						return true
					} else if targetChatID == 0 {
						go handleGhostDirectInvite(context.Background(), user, targetMaxUID, evt.RoomID, id.UserID(stateKey))
						return true
					}
				}
				return true
			} else if mem.Membership == event.MembershipLeave || mem.Membership == event.MembershipBan {
				// Propagate kicks/bans of a ghost user in a MAX group chat.
				if stateKey != "" && stateKey != string(evt.Sender) {
					targetMaxUID := parseGhostTargetID(id.UserID(stateKey))
					if targetMaxUID > 0 {
						user := globalUserManager.GetUserByMXID(evt.Sender, false)
						if user == nil {
							log.Printf("[Matrix Membership] User %s not found in UserManager, ignoring kick/ban", evt.Sender)
							return true
						}
						targetChatID := user.GetChatIDByRoomID(evt.RoomID)
						if targetChatID < 0 {
							go func(u *User, groupID int64, ghostUID int64, roomID id.RoomID) {
								var client *maxgo.Client
								if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
									client = u.MaxClient
								}
								if client == nil || !client.IsConnected() {
									sendEncryptedNotice(context.Background(), roomID, "Ошибка: ваш клиент MAX не подключен к сети.")
									return
								}
								err := client.RemoveChatMember(context.Background(), groupID, ghostUID)
								if err != nil {
									log.Printf("[Matrix -> MAX RemoveMember ERROR] Group=%d UID=%d: %v", groupID, ghostUID, err)
									sendEncryptedNotice(context.Background(), roomID, fmt.Sprintf("Ошибка удаления пользователя %d из MAX: %v", ghostUID, err))
								} else {
									log.Printf("[Matrix -> MAX RemoveMember SUCCESS] Removed UID=%d from Group=%d in MAX", ghostUID, groupID)
									sendEncryptedNotice(context.Background(), roomID, fmt.Sprintf("Пользователь MAX %d удален из группы.", ghostUID))
								}
							}(user, targetChatID, targetMaxUID, evt.RoomID)
							return true
						}
					}
				}

				user := globalUserManager.GetUserByMXID(evt.Sender, false)
				if user != nil {
					user.mu.Lock()
					var targetChatID int64
					var hasChat bool
					for cid, rid := range user.PortalRooms {
						if rid == evt.RoomID {
							targetChatID = cid
							hasChat = true
							break
						}
					}
					if evt.RoomID == user.ControlRoomID {
						user.ControlRoomID = ""
					}
					if evt.RoomID == user.SpaceRoomID {
						user.SpaceRoomID = ""
					}
					user.mu.Unlock()
					_ = user.SaveToDB()

					if hasChat {
						log.Printf("[User Left Portal Room] User %s left portal room %s (ChatID=%d). Leaving in MAX and purging...", evt.Sender, evt.RoomID, targetChatID)
						user.mu.Lock()
						user.PortalIgnored[targetChatID] = true
						user.mu.Unlock()
						user.SavePortal(targetChatID)

						go func(targetUser *User, rID id.RoomID, cID int64) {
							if targetUser != nil && targetUser.MaxClient != nil && targetUser.MaxClient.IsConnected() {
								client := targetUser.MaxClient
								if cID < 0 {
									err := client.LeaveChat(context.Background(), cID)
									if err != nil {
										log.Printf("[Matrix -> MAX Leave ERROR] Failed to leave group %d: %v", cID, err)
									} else {
										log.Printf("[Matrix -> MAX Leave SUCCESS] Left group %d in MAX", cID)
									}
								} else if cID > 0 {
									err := client.DeleteChat(context.Background(), cID)
									if err != nil {
										log.Printf("[Matrix -> MAX DeleteChat ERROR] Failed to delete chat %d: %v", cID, err)
									} else {
										log.Printf("[Matrix -> MAX DeleteChat SUCCESS] Deleted chat %d in MAX", cID)
									}
								}
							} else {
								log.Printf("[Matrix -> MAX Leave] Target user client is offline, skipping MAX LeaveChat/DeleteChat")
							}
							cleanSinglePortalRoom(context.Background(), rID, cID, true)
							if targetUser != nil {
								targetUser.DeletePortal(cID)
							}
						}(user, evt.RoomID, targetChatID)
						return true
					}
					return true
				}
			} else if mem.Membership == event.MembershipJoin {
				if evt.Sender != as.BotMXID() && globalUserManager != nil {
					for _, user := range globalUserManager.GetAllUsers() {
						if user != nil && user.ControlRoomID == evt.RoomID && evt.Sender != user.MXID {
							log.Printf("[Control Room Security] Third-party user %s joined control room %s of user %s. Unbinding control room.", evt.Sender, evt.RoomID, user.MXID)
							user.mu.Lock()
							user.ControlRoomID = ""
							user.mu.Unlock()
							_ = user.SaveToDB()
							sendEncryptedNotice(ctx, evt.RoomID, "Внимание: в служебную комнату управления вступил сторонний пользователь. Комната отключена от функций управления мостом в целях безопасности.")
							break
						}
					}
				}
				return true
			}
		}
		return true
	}

	return false
}

func handleGhostDirectInvite(ctx context.Context, u *User, targetContactID int64, roomID id.RoomID, ghostMXID id.UserID) {
	if AppConfig.Bridge.Encryption.Require {
		return
	}
	if u == nil {
		return
	}
	ghostIntent := as.Intent(ghostMXID)

	u.mu.RLock()
	viewerID := u.MaxViewerID
	isAuthed := u.IsAuthed
	u.mu.RUnlock()

	if !isAuthed || viewerID == 0 {
		_ = ghostIntent.EnsureJoined(ctx, roomID)
		sendEncryptedNotice(ctx, roomID, "<b>Ошибка:</b> ваш аккаунт Matrix не подключен к MAX.<br/><br/>Чтобы писать пользователям MAX, выполните команду <code>вход &lt;+7...&gt;</code> в диалоге с ботом моста.")
		return
	}

	dialogID := viewerID ^ targetContactID

	u.mu.RLock()
	existingRoomID := u.PortalRooms[dialogID]
	u.mu.RUnlock()

	if existingRoomID != "" && existingRoomID != roomID {
		_ = ghostIntent.EnsureJoined(ctx, roomID)
		_, _ = ghostIntent.SendNotice(ctx, roomID, fmt.Sprintf("Диалог с этим пользователем уже открыт в другой комнате: <a href=\"https://matrix.to/#/%s\">перейти в чат</a>.<br/><br/>Все сообщения синхронизируются там.", existingRoomID))
		return
	}

	// Prepare ghost profile before joining the room.
	prepareGhostProfile(ctx, ghostIntent, targetContactID)

	realName, avatarURL := resolveContactProfileForUser(ctx, u, targetContactID)
	if realName == "" {
		realName = fmt.Sprintf("Пользователь %d", targetContactID)
	}

	// Register portal mapping and update m.direct account data.
	u.mu.Lock()
	u.PortalRooms[dialogID] = roomID
	u.PortalTitles[dialogID] = realName
	if avatarURL != "" {
		u.PortalAvatars[dialogID] = avatarURL
	}
	u.PortalChatTypes[dialogID] = "DIALOG"
	u.mu.Unlock()

	u.ChatToUserID.Store(dialogID, targetContactID)
	SetRoomChatIDMapping(roomID, dialogID)
	u.SavePortal(dialogID)
	_ = u.SaveToDB()
	ensureDirectRoomMapping(u.MXID, ghostMXID, roomID)

	// Disable voice/video calls (PL 100 for call events, PL 50 for user) to hide call buttons in Element.
	disableCallsInRoom(ctx, roomID, u.MXID)

	// Link the room to the user's personal Space.
	if u.SpaceRoomID != "" {
		_, _ = as.BotIntent().SendStateEvent(ctx, u.SpaceRoomID, event.StateSpaceChild, string(roomID), map[string]interface{}{
			"via":       []string{as.HomeserverDomain},
			"suggested": true,
		})
		_, _ = as.Intent(u.MXID).SendStateEvent(ctx, roomID, event.StateSpaceParent, string(u.SpaceRoomID), map[string]interface{}{
			"via":       []string{as.HomeserverDomain},
			"canonical": true,
		})
	}

	if AppConfig.Bridge.AvatarBadge && avatarURL != "" {
		go SetBadgedRoomAvatar(context.Background(), as, dialogID, avatarURL, realName, roomID)
	}

	// Accept the invite only after room settings, call restrictions, and avatar are ready.
	if err := ghostIntent.EnsureJoined(ctx, roomID); err != nil {
		log.Printf("[Ghost Direct Join ERROR] Ghost %s failed to join room %s: %v", ghostMXID, roomID, err)
	} else {
		membershipKey := string(ghostMXID) + ":" + string(roomID)
		ghostRoomMembership.Store(membershipKey, true)
	}

	if u.MaxClient != nil && u.MaxClient.IsConnected() {
		_ = u.MaxClient.FocusChat(dialogID)
	}

	// Do not join the bridge bot here so the room remains a clean 1-on-1 DM between the user and the ghost.
}

// In manual mode membership changes only affect the local binding. Leaving
// or deleting the MAX conversation requires a separate explicit command.
func handleManualLeave(ctx context.Context, room id.RoomID, member id.UserID) {
	if room == "" || member == "" || member == as.BotMXID() || globalUserManager == nil {
		return
	}
	u := globalUserManager.GetUserByMXID(member, false)
	if u == nil {
		return
	}
	cid := u.GetChatIDByRoomID(room)
	if cid == 0 {
		u.mu.Lock()
		changed := false
		if u.ControlRoomID == room {
			u.ControlRoomID = ""
			changed = true
		}
		if u.SpaceRoomID == room {
			u.SpaceRoomID = ""
			changed = true
		}
		u.mu.Unlock()
		if changed {
			_ = u.SaveToDB()
		}
		return
	}
	unlock := lockPortalCreation(member, cid)
	defer unlock()
	u.mu.Lock()
	if u.PortalRooms[cid] != room {
		u.mu.Unlock()
		return
	}
	u.PortalIgnored[cid] = true
	u.PortalRooms[cid] = ""
	delete(u.PortalLastEvent, cid)
	u.mu.Unlock()
	u.SavePortal(cid)
	DeleteRoomChatIDMapping(room)
	clearRoomMsgMappings(room)
	if _, err := as.BotIntent().LeaveRoom(ctx, room); err != nil {
		log.Printf("[Manual portals] Could not leave disconnected Matrix room %s: %v", room, err)
	}
}
