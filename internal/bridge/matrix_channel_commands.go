package bridge

import (
	"context"
	"fmt"
	"html"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/papaklim/mautrix-max/internal/cache"
	maxgo "github.com/papaklim/mautrix-max/pkg/maxgo"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

type CachedSearchResultItem struct {
	Index   int
	ChatID  int64
	Title   string
	Type    string // "CHANNEL", "CHAT", "CONTACT"
	Link    string
	Count   int
	IconURL string
}

type SearchSession struct {
	Title string
	Items []CachedSearchResultItem
}

var userSearchSessions = cache.NewTTLCache[string, *SearchSession](1000, 30*time.Minute)

type CachedSuggestions struct {
	FetchedAt time.Time
	Items     []CachedSearchResultItem
}

var userRecommendations = cache.NewTTLCache[string, *CachedSuggestions](1000, 15*time.Minute)

func getCachedRecommendations(u *User) *CachedSuggestions {
	key := "default"
	if u != nil && u.MXID != "" {
		key = string(u.MXID)
	}
	if s, ok := userRecommendations.Load(key); ok && s != nil {
		if time.Since(s.FetchedAt) < 15*time.Minute {
			return s
		}
	}
	return nil
}

func setCachedRecommendations(u *User, items []CachedSearchResultItem) {
	s := &CachedSuggestions{
		FetchedAt: time.Now(),
		Items:     items,
	}
	key := "default"
	if u != nil && u.MXID != "" {
		key = string(u.MXID)
	}
	userRecommendations.Store(key, s)
}

func setSearchSession(u *User, session *SearchSession) {
	if u != nil && u.MXID != "" {
		userSearchSessions.Store(string(u.MXID), session)
	}
	userSearchSessions.Store("default", session)
}

func getSearchSession(u *User) *SearchSession {
	if u != nil && u.MXID != "" {
		if s, ok := userSearchSessions.Load(string(u.MXID)); ok && s != nil {
			return s
		}
	}
	if s, ok := userSearchSessions.Load("default"); ok && s != nil {
		return s
	}
	return nil
}

func getCachedSearchResult(u *User, index int) (*CachedSearchResultItem, bool) {
	session := getSearchSession(u)
	if session == nil {
		return nil, false
	}
	for _, item := range session.Items {
		if item.Index == index {
			return &item, true
		}
	}
	return nil, false
}

func formatSubscriberCount(count int) string {
	if count <= 0 {
		return ""
	}
	if count >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(count)/1_000_000.0)
	}
	if count >= 10_000 {
		return fmt.Sprintf("%dk", count/1000)
	}
	if count >= 1_000 {
		return fmt.Sprintf("%.1fk", float64(count)/1000.0)
	}
	return strconv.Itoa(count)
}

func parseIndices(arg string) ([]int, bool) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return nil, false
	}
	parts := strings.Split(arg, ",")
	var indices []int
	seen := make(map[int]bool)

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "-") {
			rangeParts := strings.SplitN(part, "-", 2)
			start, err1 := strconv.Atoi(strings.TrimSpace(rangeParts[0]))
			end, err2 := strconv.Atoi(strings.TrimSpace(rangeParts[1]))
			if err1 != nil || err2 != nil || start <= 0 || end < start {
				return nil, false
			}
			for i := start; i <= end; i++ {
				if !seen[i] {
					seen[i] = true
					indices = append(indices, i)
				}
			}
		} else {
			idx, err := strconv.Atoi(part)
			if err != nil || idx <= 0 {
				return nil, false
			}
			if !seen[idx] {
				seen[idx] = true
				indices = append(indices, idx)
			}
		}
	}
	return indices, len(indices) > 0
}

func isLikelyPhoneNumber(s string) bool {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "+") {
		return true
	}
	digits := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits++
		} else if r != '-' && r != ' ' && r != '(' && r != ')' {
			return false
		}
	}
	return digits >= 10
}

func parseCreateChatArgs(arg string) (title string, rawUsers []string) {
	arg = strings.TrimSpace(arg)
	if strings.HasPrefix(arg, "\"") {
		endIdx := strings.Index(arg[1:], "\"")
		if endIdx != -1 {
			title = arg[1 : endIdx+1]
			rest := strings.TrimSpace(arg[endIdx+2:])
			if rest != "" {
				rawUsers = strings.Fields(rest)
			}
			return
		}
	}
	fields := strings.Fields(arg)
	if len(fields) > 0 {
		title = fields[0]
		if len(fields) > 1 {
			rawUsers = fields[1:]
		}
	}
	return
}

func renderSearchPage(ctx context.Context, u *User, replyRoom id.RoomID, session *SearchSession, page int) {
	if session == nil || len(session.Items) == 0 {
		sendEncryptedNotice(ctx, replyRoom, "Нет активных результатов для отображения.")
		return
	}

	totalItems := len(session.Items)
	pageSize := 10
	totalPages := (totalItems + pageSize - 1) / pageSize
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}

	startIdx := (page - 1) * pageSize
	endIdx := startIdx + pageSize
	if endIdx > totalItems {
		endIdx = totalItems
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("<b>%s:</b><br/><br/>", session.Title))

	for i := startIdx; i < endIdx; i++ {
		item := session.Items[i]
		countStr := ""
		if item.Count > 0 {
			formatted := formatSubscriberCount(item.Count)
			if formatted != "" {
				countStr = fmt.Sprintf(" (%s)", formatted)
			}
		}
		sb.WriteString(fmt.Sprintf("%d. <b>%s</b>%s<br/>", item.Index, html.EscapeString(item.Title), countStr))
	}

	sb.WriteString(fmt.Sprintf("<br/>Страница %d из %d (всего: %d)<br/><br/>", page, totalPages, totalItems))
	sb.WriteString("<b>Управление:</b><br/>")
	sb.WriteString("• <code>вступить 1</code> — вступить в канал/группу<br/>")
	sb.WriteString("• <code>вступить 1, 3</code> — вступить в несколько<br/>")
	sb.WriteString("• <code>вступить 1-4</code> — вступить в диапазон<br/>")
	cmdPrefix := "найти"
	if strings.Contains(session.Title, "Рекомендуемые") {
		cmdPrefix = "каналы"
	}
	if page < totalPages {
		sb.WriteString(fmt.Sprintf("• <code>%s %d</code> — следующая страница<br/>", cmdPrefix, page+1))
	} else if totalPages > 1 && page > 1 {
		sb.WriteString(fmt.Sprintf("• <code>%s 1</code> — вернуться на первую страницу<br/>", cmdPrefix))
	}

	sendEncryptedNotice(ctx, replyRoom, sb.String())
}

func handleRecommendations(ctx context.Context, u *User, replyRoom id.RoomID, page int) {
	if cached := getCachedRecommendations(u); cached != nil && len(cached.Items) > 0 {
		session := &SearchSession{
			Title: "Рекомендуемые каналы в MAX",
			Items: cached.Items,
		}
		setSearchSession(u, session)
		renderSearchPage(ctx, u, replyRoom, session, page)
		return
	}

	var client *maxgo.Client
	if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
		client = u.MaxClient
	}
	if client == nil || !client.IsConnected() {
		sendEncryptedNotice(ctx, replyRoom, "Ошибка: ваш клиент MAX не подключен к серверу. Выполните вход: <code>вход <номер></code>.")
		return
	}

	sendEncryptedNotice(ctx, replyRoom, "Загрузка рекомендуемых каналов MAX...")

	go func() {
		chats, err := client.GetChannelSuggestions(context.Background())
		if err != nil {
			log.Printf("[GetChannelSuggestions Error]: %v", err)
			sendEncryptedNotice(context.Background(), replyRoom, fmt.Sprintf("Ошибка получения рекомендаций: %v", err))
			return
		}
		if len(chats) == 0 {
			sendEncryptedNotice(context.Background(), replyRoom, "Рекомендации каналов пока недоступны. Воспользуйтесь поиском: <code>найти &lt;запрос&gt;</code>")
			return
		}

		items := make([]CachedSearchResultItem, 0, len(chats))
		for idx, ch := range chats {
			items = append(items, CachedSearchResultItem{
				Index:   idx + 1,
				ChatID:  ch.ID,
				Title:   ch.Title,
				Type:    ch.Type,
				Link:    ch.Link,
				Count:   ch.ParticipantsCount,
				IconURL: ch.BaseIconURL,
			})
		}

		setCachedRecommendations(u, items)

		session := &SearchSession{
			Title: "Рекомендуемые каналы в MAX",
			Items: items,
		}
		setSearchSession(u, session)
		renderSearchPage(context.Background(), u, replyRoom, session, page)
	}()
}

func handleGlobalSearch(ctx context.Context, u *User, replyRoom id.RoomID, query string) {
	var client *maxgo.Client
	if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
		client = u.MaxClient
	}
	if client == nil || !client.IsConnected() {
		sendEncryptedNotice(ctx, replyRoom, "Ошибка: ваш клиент MAX не подключен к серверу. Выполните вход: <code>вход <номер></code>.")
		return
	}

	sendEncryptedNotice(ctx, replyRoom, fmt.Sprintf("Поиск в MAX по запросу <b>«%s»</b>...", html.EscapeString(query)))

	go func() {
		results, err := client.SearchGlobal(context.Background(), query, 40)
		if err != nil {
			log.Printf("[SearchGlobal Error] Query=%q: %v", query, err)
			sendEncryptedNotice(context.Background(), replyRoom, fmt.Sprintf("Ошибка глобального поиска: %v", err))
			return
		}
		if len(results) == 0 {
			sendEncryptedNotice(context.Background(), replyRoom, fmt.Sprintf("По запросу <b>«%s»</b> ничего не найдено.", html.EscapeString(query)))
			return
		}

		items := make([]CachedSearchResultItem, 0, len(results))
		itemIdx := 1

		for _, it := range results {
			if it.Chat != nil {
				items = append(items, CachedSearchResultItem{
					Index:   itemIdx,
					ChatID:  it.Chat.ID,
					Title:   it.Chat.Title,
					Type:    it.Chat.Type,
					Link:    it.Chat.Link,
					Count:   it.Chat.ParticipantsCount,
					IconURL: it.Chat.BaseIconURL,
				})
				itemIdx++
			} else if it.Contact != nil {
				name := extractContactDisplayName(it.Contact)
				cID := parseMaxInt64(it.Contact["id"])
				if name == "" {
					name = fmt.Sprintf("Пользователь %d", cID)
				}
				items = append(items, CachedSearchResultItem{
					Index:  itemIdx,
					ChatID: cID,
					Title:  name,
					Type:   "CONTACT",
				})
				itemIdx++
			}
		}

		session := &SearchSession{
			Title: fmt.Sprintf("Результаты поиска по запросу «%s»", html.EscapeString(query)),
			Items: items,
		}
		setSearchSession(u, session)
		renderSearchPage(context.Background(), u, replyRoom, session, 1)
	}()
}

func handleShowPage(ctx context.Context, u *User, replyRoom id.RoomID, page int) {
	session := getSearchSession(u)
	if session == nil || len(session.Items) == 0 {
		sendEncryptedNotice(ctx, replyRoom, "Нет активных результатов поиска. Сначала выполните: <code>найти &lt;запрос&gt;</code> или <code>найти</code>")
		return
	}
	renderSearchPage(ctx, u, replyRoom, session, page)
}

func handleSubscribeCommand(ctx context.Context, u *User, replyRoom id.RoomID, arg string) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		sendEncryptedNotice(ctx, replyRoom, "Укажите номер из поиска или ссылку: <code>вступить 1</code> или <code>вступить 1, 3</code> или <code>вступить 1-4</code>")
		return
	}

	if indices, ok := parseIndices(arg); ok {
		for _, idx := range indices {
			cached, exists := getCachedSearchResult(u, idx)
			if !exists {
				sendEncryptedNotice(ctx, replyRoom, fmt.Sprintf("Результат под номером %d не найден в кэше поиска.", idx))
				continue
			}
			if cached.Type == "CONTACT" {
				sendEncryptedNotice(ctx, replyRoom, fmt.Sprintf("<b>%s</b> — это профиль пользователя, а не канал. Для создания диалога используйте: <code>поиск +7...</code>", cached.Title))
				continue
			}
			if cached.Link != "" {
				handleJoinChatLink(ctx, u, replyRoom, cached.Link)
			} else if cached.ChatID != 0 {
				handleJoinChatLink(ctx, u, replyRoom, fmt.Sprintf("%d", cached.ChatID))
			} else {
				sendEncryptedNotice(ctx, replyRoom, fmt.Sprintf("У канала <b>«%s»</b> отсутствует ссылка для вступления.", cached.Title))
			}
		}
		return
	}

	handleJoinChatLink(ctx, u, replyRoom, arg)
}

func handleCreateGroupCommand(ctx context.Context, u *User, replyRoom id.RoomID, arg string) {
	title, rawUsers := parseCreateChatArgs(arg)
	if title == "" {
		sendEncryptedNotice(ctx, replyRoom, "Укажите название группы: <code>создать-группу \"Название\" [ID или контакты...]</code>")
		return
	}
	var client *maxgo.Client
	if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
		client = u.MaxClient
	}
	if client == nil || !client.IsConnected() {
		sendEncryptedNotice(ctx, replyRoom, "Ошибка: ваш клиент MAX не подключен к серверу. Выполните вход: <code>вход <номер></code>.")
		return
	}

	sendEncryptedNotice(ctx, replyRoom, fmt.Sprintf("Создание группы <b>«%s»</b> в MAX...", html.EscapeString(title)))
	go func() {
		var userIDs []int64
		for _, ru := range rawUsers {
			if idVal, err := strconv.ParseInt(ru, 10, 64); err == nil && idVal != 0 {
				userIDs = append(userIDs, idVal)
			}
		}
		chat, err := client.CreateChatOrChannel(context.Background(), title, "CHAT", userIDs)
		if err != nil {
			log.Printf("[CreateChat Error] Title=%q: %v", title, err)
			sendEncryptedNotice(context.Background(), replyRoom, fmt.Sprintf("Ошибка создания группы: %v", err))
			return
		}
		handleCreatedChat(context.Background(), u, replyRoom, chat)
	}()
}

func handleCreateChannelCommand(ctx context.Context, u *User, replyRoom id.RoomID, arg string) {
	title, _ := parseCreateChatArgs(arg)
	if title == "" {
		sendEncryptedNotice(ctx, replyRoom, "Укажите название канала: <code>создать-канал \"Название\"</code>")
		return
	}
	var client *maxgo.Client
	if u != nil && u.MaxClient != nil && u.MaxClient.IsConnected() {
		client = u.MaxClient
	}
	if client == nil || !client.IsConnected() {
		sendEncryptedNotice(ctx, replyRoom, "Ошибка: ваш клиент MAX не подключен к серверу. Выполните вход: <code>вход <номер></code>.")
		return
	}

	sendEncryptedNotice(ctx, replyRoom, fmt.Sprintf("Создание канала <b>«%s»</b> в MAX...", html.EscapeString(title)))
	go func() {
		chat, err := client.CreateChatOrChannel(context.Background(), title, "CHANNEL", nil)
		if err != nil {
			log.Printf("[CreateChannel Error] Title=%q: %v", title, err)
			sendEncryptedNotice(context.Background(), replyRoom, fmt.Sprintf("Ошибка создания канала: %v", err))
			return
		}
		handleCreatedChat(context.Background(), u, replyRoom, chat)
	}()
}

func handleCreatedChat(ctx context.Context, u *User, replyRoom id.RoomID, chat *maxgo.GlobalSearchChat) {
	if chat == nil || chat.ID == 0 {
		sendEncryptedNotice(ctx, replyRoom, "Ошибка: не удалось получить данные созданного чата.")
		return
	}
	cid := chat.ID
	if (chat.Type == "CHAT" || chat.Type == "GROUP" || chat.Type == "CHANNEL" || chat.Type == "BROADCAST") && cid > 0 {
		cid = -cid
	}

	if u != nil {
		u.mu.Lock()
		u.PortalTitles[cid] = chat.Title
		u.PortalChatTypes[cid] = chat.Type
		u.PortalCanWrite[cid] = true // Creator always has write permission.
		if chat.Description != "" {
			u.PortalTopics[cid] = chat.Description
		}
		u.mu.Unlock()
		u.SavePortal(cid)
	}

	portalRoom := openPortalRoom(ctx, as, u, cid, chat.Title, chat.Type, chat.Description)
	if portalRoom != "" {
		var targetMXID id.UserID
		if u != nil {
			targetMXID = u.MXID
		}
		if targetMXID != "" {
			_, _ = as.BotIntent().InviteUser(ctx, portalRoom, &mautrix.ReqInviteUser{UserID: targetMXID})
		}
		spaceID := resolveOrCreateSpaceForUser(ctx, as, u, false)
		if spaceID != "" {
			ensureSpaceChild(ctx, spaceID, portalRoom, true)
		}

		typeName := "Группа"
		if chat.Type == "CHANNEL" {
			typeName = "Канал"
		}
		sendEncryptedNotice(ctx, replyRoom, fmt.Sprintf("%s <b>«%s»</b> успешно создан в MAX.<br/>Приглашение отправлено в ваш список комнат.", typeName, html.EscapeString(chat.Title)))
	} else {
		sendEncryptedNotice(ctx, replyRoom, fmt.Sprintf("Чат <b>«%s»</b> создан в MAX, но возникла ошибка создания комнаты в Matrix.", html.EscapeString(chat.Title)))
	}
}
