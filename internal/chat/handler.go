// Package chat — чати, повідомлення, курсори прочитання, групи і пошук користувачів.
package chat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"termigram-server/internal/db"
	"termigram-server/internal/logger"
	"termigram-server/internal/messenger"
	"termigram-server/internal/session"
	"termigram-server/internal/text"
	"termigram-server/pb"
)

const (
	maxGroupMembers = 100
	maxTitle        = 64
	maxSearch       = 20
	pushTimeout     = 30 * time.Second
)

type Handler struct {
	db        *bun.DB
	sessions  *session.Service
	messenger *messenger.Service
}

func NewHandler(d *bun.DB, sessions *session.Service, m *messenger.Service) *Handler {
	h := &Handler{db: d, sessions: sessions, messenger: m}
	sessions.OnPresence(h.broadcastPresence)
	return h
}

// userOf повертає користувача сесії; "" — вхід не виконано, запит слід проігнорувати.
func (h *Handler) userOf(r messenger.Request) string {
	userID := h.sessions.User(r.SessionID)
	if userID == "" {
		logger.Warn("[Chat] Unauthorized session %s", logger.ShortID(r.SessionID))
	}
	return userID
}

// Лише публічні поля: email іншим користувачам не передається
func (h *Handler) publicUser(u *db.User) *pb.User {
	return &pb.User{Id: u.ID, Username: u.Username, DisplayName: u.DisplayName, IsOnline: h.sessions.Online(u.ID)}
}

func (h *Handler) publicUsers(users []db.User) []*pb.User {
	out := make([]*pb.User, len(users))
	for i := range users {
		out[i] = h.publicUser(&users[i])
	}
	return out
}

func (h *Handler) SendMessage(ctx context.Context, r messenger.Request, req *pb.SendMessageRequest) {
	if invalid := text.ValidateMessage(req.GetText()); invalid != "" {
		h.messenger.Error(r, 400, invalid)
		return
	}
	chat, saved, err := h.send(ctx, h.sessions.User(r.SessionID), req)
	if err != nil {
		logger.Error("[Chat] Error processing message: %v", err)
		h.messenger.Error(r, 500, "Failed to send the message")
		return
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_SendMessageRes{SendMessageRes: &pb.SendMessageResponse{
		Success: true, MessageId: saved.ID, CreatedAt: saved.CreatedAt.UnixMilli()}}})
	// Порожній RequestID позначає нове повідомлення
	h.messenger.Push(chat.userIDs(), messenger.Push{Payload: &pb.ServerPayload{Payload: &pb.ServerPayload_NewMessage{
		NewMessage: &pb.NewMessageNotification{Message: messageProto(saved, chat.member(saved.SenderID).DisplayName)}}}})
}

func (h *Handler) send(ctx context.Context, senderID string, req *pb.SendMessageRequest) (*room, *db.Message, error) {
	if senderID == "" {
		return nil, nil, fmt.Errorf("session is not authenticated")
	}
	chat, err := loadRoom(ctx, h.db, req.GetChatId())
	if err != nil {
		return nil, nil, err
	}
	if chat == nil {
		return nil, nil, fmt.Errorf("chat not found")
	}
	if chat.member(senderID) == nil {
		return nil, nil, fmt.Errorf("sender is not a participant of this chat")
	}
	saved, err := storeMessage(ctx, h.db, chat.ID, senderID, req.GetText(), false)
	if err != nil {
		return nil, nil, err
	}
	// Чат знову з'являється у списку тих, хто видалив його в себе
	_, err = h.db.NewUpdate().Model((*db.ChatClear)(nil)).Set("hidden = FALSE").Where(`"chatId" = ?`, chat.ID).Where("hidden = TRUE").Exec(ctx)
	return chat, saved, err
}

func (h *Handler) GetChats(ctx context.Context, r messenger.Request, req *pb.GetChatsRequest) {
	userID := h.userOf(r)
	if userID == "" {
		return
	}
	res, err := h.listChats(ctx, userID, req)
	if err != nil {
		logger.Error("[Chat] Error fetching chats for session %s: %v", logger.ShortID(r.SessionID), err)
		h.messenger.Error(r, 500, "Failed to fetch dialogs")
		return
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_GetChatsRes{GetChatsRes: res}})
}

func (h *Handler) listChats(ctx context.Context, userID string, req *pb.GetChatsRequest) (*pb.GetChatsResponse, error) {
	limit, offset := db.Page(req.GetLimit(), req.GetOffset())
	var page []string
	err := h.db.NewRaw(`SELECT c.id FROM chats c
		JOIN chat_users cu ON cu."chatId" = c.id
		LEFT JOIN chat_clears cc ON cc."chatId" = c.id AND cc."userId" = cu."userId"
		WHERE cu."userId" = ? AND COALESCE(cc.hidden, FALSE) = FALSE
		ORDER BY COALESCE(
			(SELECT m."createdAt" FROM messages m WHERE m."chatId" = c.id
				AND (cc."clearedAt" IS NULL OR m."createdAt" > cc."clearedAt")
				ORDER BY m.seq DESC LIMIT 1),
			cc."clearedAt", c."createdAt") DESC, c.id
		LIMIT ? OFFSET ?`, userID, limit+1, offset).Scan(ctx, &page)
	if err != nil {
		return nil, err
	}
	res := &pb.GetChatsResponse{Success: true}
	page, res.HasMore = db.SplitPage(page, limit)
	if len(page) == 0 {
		return res, nil
	}

	var chats []struct {
		db.Chat  `bun:",extend"`
		PeerName string  `bun:"peer_name"`
		LastText string  `bun:"last_text"`
		LastTime db.Time `bun:"last_time"`
	}
	last := func(column string) *bun.SelectQuery {
		return h.db.NewSelect().Model((*db.Message)(nil)).Column(column).Where(`m."chatId" = c.id`).Where(notCleared, userID).
			OrderExpr("m.seq DESC").Limit(1)
	}
	peer := h.db.NewSelect().Model((*db.ChatMember)(nil)).ColumnExpr(`u."displayName"`).Join(`JOIN users u ON u.id = cm."userId"`).
		Where(`cm."chatId" = c.id`).Where(`cm."userId" <> ?`, userID).Limit(1)
	err = h.db.NewSelect().Model(&chats).ColumnExpr("c.*").
		ColumnExpr("(?) AS peer_name", peer).ColumnExpr("(?) AS last_text", last("text")).ColumnExpr("(?) AS last_time", last("createdAt")).
		Where("c.id IN (?)", bun.List(page)).Scan(ctx)
	if err != nil {
		return nil, err
	}
	var all []db.ChatMember
	if err := h.db.NewSelect().Model(&all).Relation("User", db.PublicUser).Where(`cm."chatId" IN (?)`, bun.List(page)).Scan(ctx); err != nil {
		return nil, err
	}
	members, known := map[string][]db.ChatMember{}, map[string]bool{}
	for _, m := range all {
		members[m.ChatID] = append(members[m.ChatID], m)
		if !known[m.UserID] {
			known[m.UserID] = true
			res.Users = append(res.Users, h.publicUser(m.User))
		}
	}

	for _, c := range chats {
		item := &pb.ChatItem{ChatId: c.ID, Name: c.Title, LastMessage: c.LastText, Type: pb.ChatType_GROUP}
		if !c.IsGroup {
			item.Type, item.Name = pb.ChatType_DIRECT, c.PeerName
			if item.Name == "" {
				item.Name = "Unknown"
			}
		}
		at := c.LastTime
		if at.IsZero() {
			at = c.CreatedAt
		}
		item.LastMessageTime, item.UpdatedAt = at.UnixMilli(), at.UnixMilli()
		for _, m := range members[c.ID] {
			item.Participants = append(item.Participants, m.UserID)
		}
		applyView(item, c.LastSeq, members[c.ID], userID)
		res.Chats = append(res.Chats, item)
	}
	order := make(map[string]int, len(page))
	for i, id := range page {
		order[id] = i
	}
	slices.SortFunc(res.Chats, func(a, b *pb.ChatItem) int { return order[a.ChatId] - order[b.ChatId] })
	return res, nil
}

// MarkAsRead — для старих клієнтів; замість нього UpdateCursor.
func (h *Handler) MarkAsRead(ctx context.Context, r messenger.Request, req *pb.MarkAsReadRequest) {
	userID := h.userOf(r)
	if userID == "" {
		return
	}
	if err := h.applyCursor(ctx, r, userID, req.GetChatId(), toEnd, toEnd); err != nil {
		logger.Error("[Chat] Error marking as read: %v", err)
		return
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_MarkAsReadRes{MarkAsReadRes: &pb.MarkAsReadResponse{
		Success: true, ChatId: req.GetChatId()}}})
}

func (h *Handler) UpdateCursor(ctx context.Context, r messenger.Request, req *pb.UpdateCursor) {
	userID := h.userOf(r)
	if userID == "" {
		return
	}
	seq := func(v uint64) int64 { return int64(min(v, math.MaxInt64)) }
	if err := h.applyCursor(ctx, r, userID, req.GetRoomId(), seq(req.GetDeliveredSeq()), seq(req.GetReadSeq())); err != nil {
		logger.Error("[Chat] Error updating cursor: %v", err)
	}
}

func (h *Handler) applyCursor(ctx context.Context, r messenger.Request, userID, chatID string, delivered, read int64) error {
	move, err := moveCursor(ctx, h.db, chatID, userID, delivered, read)
	if err != nil || move == nil {
		return err
	}
	targets := move.affected
	if move.readMoved {
		// Власним іншим сесіям — лише прочитане: від нього залежить лічильник непрочитаних
		targets = append(targets, userID)
	}
	h.messenger.Push(targets, messenger.Push{RequestID: "push-cursor", ExceptSession: r.SessionID, Payload: &pb.ServerPayload{
		Payload: &pb.ServerPayload_CursorUpdated{CursorUpdated: &pb.CursorUpdated{
			RoomId: chatID, UserId: userID, DeliveredSeq: uint64(move.delivered), ReadSeq: uint64(move.read)}}}})
	return nil
}

// Typing лише пересилає подію: вона не потрапляє ні в БД, ні в чергу (QoS 0, тільки активні сесії).
func (h *Handler) Typing(ctx context.Context, r messenger.Request, req *pb.TypingEvent) {
	userID := h.userOf(r)
	if userID == "" || req.GetChatId() == "" {
		return
	}
	var members []string
	if err := h.db.NewSelect().Model((*db.ChatMember)(nil)).Column("userId").Where(`"chatId" = ?`, req.GetChatId()).Scan(ctx, &members); err != nil {
		logger.Error("[Chat] Error relaying typing: %v", err)
		return
	}
	me := slices.Index(members, userID)
	if me < 0 {
		logger.Warn("[Chat] Session %s: typing in a foreign chat", logger.ShortID(r.SessionID))
		return
	}
	h.messenger.Push(slices.Delete(members, me, me+1), messenger.Push{RequestID: "push-typing", FireAndForget: true, Payload: &pb.ServerPayload{
		Payload: &pb.ServerPayload_Typing{Typing: &pb.TypingEvent{ChatId: req.GetChatId(), UserId: userID, IsTyping: req.GetIsTyping()}}}})
}

func (h *Handler) GetMessages(ctx context.Context, r messenger.Request, req *pb.GetMessagesRequest) {
	userID := h.userOf(r)
	if userID == "" {
		return
	}
	res, err := h.history(ctx, userID, req)
	if err != nil {
		logger.Error("[Chat] Error fetching messages: %v", err)
		h.messenger.Error(r, 500, "Failed to load messages")
		return
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_GetMessagesRes{GetMessagesRes: res}})
}

func (h *Handler) history(ctx context.Context, userID string, req *pb.GetMessagesRequest) (*pb.GetMessagesResponse, error) {
	chatID := req.GetChatId()
	res := &pb.GetMessagesResponse{ChatId: chatID}
	// Тільки учасник чату може читати історію
	member, err := h.db.NewSelect().Model((*db.ChatMember)(nil)).Where(`"chatId" = ?`, chatID).Where(`"userId" = ?`, userID).Exists(ctx)
	if err != nil {
		return nil, err
	}
	if !member {
		logger.Warn("[Chat] User %s is not a member of the requested chat", userID)
		return res, nil
	}
	limit, _ := db.Page(req.GetLimit(), 0)
	var rows []*db.Message
	q := h.db.NewSelect().Model(&rows).Relation("Sender", db.PublicUser).
		Where(`m."chatId" = ?`, chatID).Where(notCleared, userID).OrderExpr("m.seq DESC").Limit(limit + 1)
	if before := req.GetBeforeMessageId(); before != "" {
		// Старіші за вказане повідомлення: seq однозначно задає порядок у чаті
		q.Where(`m.seq < (SELECT b.seq FROM messages b WHERE b.id = ? AND b."chatId" = ?)`, before, chatID)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	rows, res.HasMore = db.SplitPage(rows, limit)
	slices.Reverse(rows)
	for _, m := range rows {
		res.Messages = append(res.Messages, messageProto(m, m.Sender.DisplayName))
	}
	return res, nil
}

func (h *Handler) CreateDialog(ctx context.Context, r messenger.Request, req *pb.CreateDialogRequest) {
	userID := h.userOf(r)
	if userID == "" {
		return
	}
	res, err := h.createDialog(ctx, userID, req)
	if err != nil {
		// Без відповіді, як і в сервері на NestJS
		logger.Error("[Chat] Error creating dialog: %v", err)
		return
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_CreateDialogRes{CreateDialogRes: res}})
	// Групу одразу показуємо всім онлайн-учасникам. Особистий чат з'являється
	// у співрозмовника при першому повідомленні.
	if res.Success && res.Chat.Type == pb.ChatType_GROUP {
		h.messenger.Push(res.Chat.Participants, messenger.Push{RequestID: "push-chat", ExceptSession: r.SessionID,
			Payload: &pb.ServerPayload{Payload: &pb.ServerPayload_ChatCreated{ChatCreated: &pb.ChatCreatedNotification{Chat: res.Chat}}}})
	}
}

func (h *Handler) createDialog(ctx context.Context, userID string, req *pb.CreateDialogRequest) (*pb.CreateDialogResponse, error) {
	fail := func(message string) (*pb.CreateDialogResponse, error) {
		return &pb.CreateDialogResponse{ErrorMessage: message}, nil
	}
	participants := []string{userID}
	seen := map[string]bool{userID: true, "": true}
	for _, id := range req.GetParticipants() {
		if !seen[id] {
			seen[id] = true
			participants = append(participants, id)
		}
	}
	isGroup := req.GetType() == pb.ChatType_GROUP
	title := ""
	if isGroup {
		title = text.Trim(req.GetName())
		if n := text.UTF16Len(title); n < 1 || n > maxTitle {
			return fail(fmt.Sprintf("Group name must be 1-%d characters long", maxTitle))
		}
		if len(participants) < 2 {
			return fail("Select at least one member")
		}
		if len(participants) > maxGroupMembers {
			return fail(fmt.Sprintf("Too many members (max %d)", maxGroupMembers))
		}
	} else {
		if len(participants) != 2 {
			return fail("Direct chat requires exactly one peer")
		}
		// Особистий чат між двома користувачами один. Клієнт міг його не бачити:
		// він завантажує список чатів посторінково.
		chat, err := h.existingDialog(ctx, userID, participants, req.GetExistingOnly())
		if err != nil {
			return nil, err
		}
		if chat != nil {
			return &pb.CreateDialogResponse{Success: true, Chat: chat}, nil
		}
		if req.GetExistingOnly() {
			return fail("Chat not found")
		}
	}

	users, err := loadUsers(ctx, h.db, participants)
	if err != nil {
		return nil, err
	}
	if len(users) != len(participants) {
		logger.Warn("[Chat] Some participants not found for createDialog")
		return fail("One or more participants not found")
	}

	now := db.Now()
	chat := &db.Chat{ID: uuid.NewString(), Title: title, IsGroup: isGroup, CreatedAt: now, UpdatedAt: now}
	members := make([]db.ChatMember, len(users))
	for i, u := range users {
		members[i] = db.ChatMember{ChatID: chat.ID, UserID: u.ID}
	}
	err = h.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewInsert().Model(chat).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewInsert().Model(&members).Exec(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}
	logger.Info("[Chat] Created new chat %s (Group: %t, members: %d)", chat.ID, isGroup, len(users))
	return &pb.CreateDialogResponse{Success: true, Chat: &pb.ChatItem{
		ChatId: chat.ID, Name: title, UpdatedAt: now.UnixMilli(), LastMessageTime: now.UnixMilli(), Type: req.GetType(),
		Participants: (&room{chat, members}).userIDs(),
	}}, nil
}

// existingDialog повертає наявний особистий чат. nil — його немає або (existingOnly) користувач його видалив.
func (h *Handler) existingDialog(ctx context.Context, userID string, participants []string, existingOnly bool) (*pb.ChatItem, error) {
	chat := &db.Chat{}
	err := h.db.NewSelect().Model(chat).
		Join(`JOIN chat_users me ON me."chatId" = c.id AND me."userId" = ?`, userID).
		Join(`JOIN chat_users peer ON peer."chatId" = c.id AND peer."userId" = ?`, participants[1]).
		Where(`c."isGroup" = FALSE`).OrderExpr(`c."createdAt"`).Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	hidden, err := h.db.NewSelect().Model((*db.ChatClear)(nil)).Where(`"chatId" = ?`, chat.ID).Where(`"userId" = ?`, userID).
		Where("hidden = TRUE").Exists(ctx)
	if err != nil || hidden && existingOnly {
		return nil, err
	}
	at := chat.CreatedAt
	if hidden {
		// Користувач раніше видалив цей чат: повертаємо його порожнім, на початок списку
		at = db.Now()
		if _, err := h.db.NewUpdate().Model((*db.ChatClear)(nil)).Set("hidden = FALSE").Set(`"clearedAt" = ?`, at).
			Where(`"chatId" = ?`, chat.ID).Where(`"userId" = ?`, userID).Exec(ctx); err != nil {
			return nil, err
		}
	}
	var members []db.ChatMember
	if err := h.db.NewSelect().Model(&members).Where(`"chatId" = ?`, chat.ID).Scan(ctx); err != nil {
		return nil, err
	}
	item := &pb.ChatItem{ChatId: chat.ID, UpdatedAt: at.UnixMilli(), LastMessageTime: at.UnixMilli(), Participants: participants}
	applyView(item, chat.LastSeq, members, userID)
	return item, nil
}

func (h *Handler) LeaveGroup(ctx context.Context, r messenger.Request, req *pb.LeaveGroupRequest) {
	userID := h.userOf(r)
	if userID == "" {
		return
	}
	chatID := req.GetChatId()
	reply := func(errorMessage string) {
		h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_LeaveGroupRes{LeaveGroupRes: &pb.LeaveGroupResponse{
			Success: errorMessage == "", ChatId: chatID, ErrorMessage: errorMessage}}})
	}
	failed := func(err error) {
		logger.Error("[Chat] Error leaving group: %v", err)
		reply("Failed to leave the group")
	}

	chat, err := loadRoom(ctx, h.db, chatID)
	switch {
	case err != nil:
		failed(err)
		return
	case chat == nil:
		reply("Chat not found")
		return
	case !chat.IsGroup:
		reply("Only group chats can be left")
		return
	}
	leaver := chat.member(userID)
	if leaver == nil {
		reply("You are not a member of this group")
		return
	}
	var remaining []string
	for _, id := range chat.userIDs() {
		if id != userID {
			remaining = append(remaining, id)
		}
	}

	var system *db.Message
	err = h.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) (err error) {
		if _, err = tx.NewDelete().Model((*db.ChatMember)(nil)).Where(`"chatId" = ?`, chatID).Where(`"userId" = ?`, userID).Exec(ctx); err != nil {
			return err
		}
		if len(remaining) > 0 {
			system, err = storeMessage(ctx, tx, chatID, userID, leaver.DisplayName+" left the group", true)
			return err
		}
		// Нікого не лишилось — видаляємо групу. Спершу повідомлення: messages.chatId має ON DELETE NO ACTION
		if _, err = tx.NewDelete().Model((*db.Message)(nil)).Where(`"chatId" = ?`, chatID).Exec(ctx); err != nil {
			return err
		}
		_, err = tx.NewDelete().Model((*db.Chat)(nil)).Where("id = ?", chatID).Exec(ctx)
		return err
	})
	if err != nil {
		failed(err)
		return
	}
	logger.Info("[Chat] User %s left group %s; remaining: %d", userID, chatID, len(remaining))

	reply("")
	h.pushRemoved(r, userID, chatID)
	if system != nil {
		h.messenger.Push(remaining, messenger.Push{RequestID: "push-member-left", Payload: &pb.ServerPayload{
			Payload: &pb.ServerPayload_MemberLeft{MemberLeft: &pb.GroupMemberLeftNotification{
				ChatId: chatID, UserId: userID, Participants: remaining, SystemMessage: messageProto(system, leaver.DisplayName)}}}})
	}
}

// Інші сесії користувача прибирають чат зі списку
func (h *Handler) pushRemoved(r messenger.Request, userID, chatID string) {
	h.messenger.Push([]string{userID}, messenger.Push{RequestID: "push-chat-removed", ExceptSession: r.SessionID,
		Payload: &pb.ServerPayload{Payload: &pb.ServerPayload_ChatRemoved{ChatRemoved: &pb.ChatRemovedNotification{ChatId: chatID}}}})
}

func (h *Handler) DeleteDialog(ctx context.Context, r messenger.Request, req *pb.DeleteDialogRequest) {
	userID := h.sessions.User(r.SessionID)
	if userID == "" {
		h.messenger.Error(r, 401, "Not logged in")
		return
	}
	chatID := req.GetChatId()
	reply := func(errorMessage string) {
		h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_DeleteDialogRes{DeleteDialogRes: &pb.DeleteDialogResponse{
			Success: errorMessage == "", ChatId: chatID, ErrorMessage: errorMessage}}})
	}
	failed := func(err error) {
		logger.Error("[Chat] Error deleting dialog: %v", err)
		reply("Failed to delete the dialog")
	}
	chat, err := loadRoom(ctx, h.db, chatID)
	switch {
	case err != nil:
		failed(err)
		return
	case chat == nil || chat.member(userID) == nil:
		reply("Dialog not found")
		return
	case chat.IsGroup:
		reply("Leave the room instead")
		return
	}
	err = h.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewInsert().Model(&db.ChatClear{ChatID: chatID, UserID: userID, ClearedAt: db.Now(), Hidden: true}).
			On(`CONFLICT ("chatId", "userId") DO UPDATE`).Set(`"clearedAt" = EXCLUDED."clearedAt"`).Set("hidden = TRUE").Exec(ctx); err != nil {
			return err
		}
		// Видалене не має лишитися непрочитаним, коли чат повернеться
		_, err := moveCursor(ctx, tx, chatID, userID, toEnd, toEnd)
		return err
	})
	if err != nil {
		failed(err)
		return
	}
	logger.Info("[Chat] User %s deleted dialog %s", userID, chatID)
	reply("")
	h.pushRemoved(r, userID, chatID)
}

func (h *Handler) AddGroupMember(ctx context.Context, r messenger.Request, req *pb.AddGroupMemberRequest) {
	requester := h.userOf(r)
	if requester == "" {
		return
	}
	chatID := req.GetChatId()
	reply := func(errorMessage string) {
		h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_AddGroupMemberRes{AddGroupMemberRes: &pb.AddGroupMemberResponse{
			Success: errorMessage == "", ChatId: chatID, ErrorMessage: errorMessage}}})
	}
	const already = "User is already in this room"
	failed := func(err error) {
		if db.IsUniqueViolation(err) {
			reply(already)
			return
		}
		logger.Error("[Chat] Error adding a group member: %v", err)
		reply("Failed to add the user")
	}

	chat, err := loadRoom(ctx, h.db, chatID)
	switch {
	case err != nil:
		failed(err)
		return
	case chat == nil || chat.member(requester) == nil: // чужим не підказуємо, чи існує така кімната
		reply("Room not found")
		return
	case !chat.IsGroup:
		reply("Members can only be added to group rooms")
		return
	case chat.member(req.GetUserId()) != nil:
		reply(already)
		return
	case len(chat.members) >= maxGroupMembers:
		reply(fmt.Sprintf("Too many members (max %d)", maxGroupMembers))
		return
	}
	found, err := loadUsers(ctx, h.db, []string{req.GetUserId()})
	if err != nil {
		failed(err)
		return
	}
	if len(found) == 0 {
		reply("User not found")
		return
	}
	added, previous := &found[0], chat.userIDs()
	participants := append(slices.Clone(previous), added.ID)

	var system *db.Message
	err = h.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) (err error) {
		// Первинний ключ chat_users не дасть додати того самого користувача двічі
		if _, err = tx.NewInsert().Model(&db.ChatMember{ChatID: chatID, UserID: added.ID}).Exec(ctx); err != nil {
			return err
		}
		system, err = storeMessage(ctx, tx, chatID, added.ID, fmt.Sprintf("%s (@%s) joined the room", added.DisplayName, added.Username), true)
		if err != nil {
			return err
		}
		// Історія до приєднання не вважається непрочитаною
		return advance(ctx, tx, chatID, added.ID, system.Seq-1, system.Seq-1)
	})
	if err != nil {
		failed(err)
		return
	}
	logger.Info("[Chat] User %s added %s to group %s", requester, added.ID, chatID)

	reply("")
	h.messenger.Push(previous, messenger.Push{RequestID: "push-member-joined", Payload: &pb.ServerPayload{
		Payload: &pb.ServerPayload_MemberJoined{MemberJoined: &pb.GroupMemberJoinedNotification{
			ChatId: chatID, User: h.publicUser(added), Participants: participants, SystemMessage: messageProto(system, added.DisplayName)}}}})
	at := system.CreatedAt.UnixMilli()
	h.messenger.Push([]string{added.ID}, messenger.Push{RequestID: "push-chat", Payload: &pb.ServerPayload{
		Payload: &pb.ServerPayload_ChatCreated{ChatCreated: &pb.ChatCreatedNotification{Chat: &pb.ChatItem{
			ChatId: chatID, Name: chat.Title, LastMessage: system.Text, UpdatedAt: at, LastMessageTime: at, UnreadCount: 1,
			LastSeq: uint64(system.Seq), ReadSeq: uint64(system.Seq - 1), Type: pb.ChatType_GROUP, Participants: participants}}}}})
}

func (h *Handler) GetUsers(ctx context.Context, r messenger.Request, req *pb.GetUsersRequest) {
	if h.userOf(r) == "" {
		return
	}
	users, err := loadUsers(ctx, h.db, req.GetUserIds())
	if err != nil {
		logger.Error("[Chat] Error fetching users: %v", err)
		return
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_GetUsersRes{GetUsersRes: &pb.GetUsersResponse{Users: h.publicUsers(users)}}})
}

func (h *Handler) SearchUsers(ctx context.Context, r messenger.Request, req *pb.SearchUsersRequest) {
	userID := h.userOf(r)
	if userID == "" {
		return
	}
	query := text.Trim(req.GetQuery())
	username := text.NormalizeUsername(query)
	var users []db.User
	if username != "" { // сам "@" збігся б з усіма
		limit := int64(maxSearch)
		if n := int64(req.GetLimit()); n != 0 {
			limit = min(max(n, 1), maxSearch)
		}
		escaped := text.EscapeLike(username)
		err := db.PublicUser(h.db.NewSelect().Model(&users)).
			Where("u.id <> ?", userID).
			WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
				q.Where(`u.username LIKE ? ESCAPE '\'`, "%"+escaped+"%")
				if !strings.HasPrefix(query, "@") {
					q.WhereOr(`u."displayNameNorm" LIKE ? ESCAPE '\'`, "%"+text.EscapeLike(text.NormalizeDisplayName(query))+"%")
				}
				return q
			}).
			// Точний збіг і збіг із початку username — перші, щоб ліміт їх не відрізав
			OrderExpr(`CASE WHEN u.username = ? THEN 0 WHEN u.username LIKE ? ESCAPE '\' THEN 1 ELSE 2 END, u.username`, username, escaped+"%").
			Limit(limit).Scan(ctx)
		if err != nil {
			logger.Error("[Chat] Error searching users: %v", err)
			h.messenger.Error(r, 500, "Search failed")
			return
		}
	}
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_SearchUsersRes{SearchUsersRes: &pb.SearchUsersResponse{
		Query: query, Users: h.publicUsers(users)}}})
}

func (h *Handler) broadcastPresence(p session.Presence) {
	ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
	defer cancel()
	audience, err := h.messenger.Audience(ctx, p.UserID)
	if err != nil {
		logger.Error("[Chat] Error broadcasting presence: %v", err)
		return
	}
	h.messenger.Push(audience, messenger.Push{RequestID: "push-presence", Payload: &pb.ServerPayload{
		Payload: &pb.ServerPayload_Presence{Presence: &pb.UserPresenceUpdate{
			UserId: p.UserID, IsOnline: p.Online, LastSeen: p.LastSeen.UnixMilli()}}}})
}
