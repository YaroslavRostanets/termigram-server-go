package e2e

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"termigram-server/pb"
)

const password = "Passw0rd!"

func register(username, pass, name, email string) *pb.SessionPayload {
	return &pb.SessionPayload{Payload: &pb.SessionPayload_RegisterReq{RegisterReq: &pb.RegisterRequest{
		Username: username, Password: pass, DisplayName: name, Email: email}}}
}

func verify(email, code string) *pb.SessionPayload {
	return &pb.SessionPayload{Payload: &pb.SessionPayload_VerifyEmailReq{VerifyEmailReq: &pb.VerifyEmailRequest{Email: email, Code: code}}}
}

func sendText(chat, text string) *pb.SessionPayload {
	return &pb.SessionPayload{Payload: &pb.SessionPayload_SendMessageReq{SendMessageReq: &pb.SendMessageRequest{ChatId: chat, Text: text}}}
}

func dialog(kind pb.ChatType, name string, existing bool, members ...string) *pb.SessionPayload {
	return &pb.SessionPayload{Payload: &pb.SessionPayload_CreateDialogReq{CreateDialogReq: &pb.CreateDialogRequest{
		Type: kind, Name: name, Participants: members, ExistingOnly: existing}}}
}

func readTo(chat string, delivered, read uint64) *pb.SessionPayload {
	return &pb.SessionPayload{Payload: &pb.SessionPayload_UpdateCursorReq{UpdateCursorReq: &pb.UpdateCursor{
		RoomId: chat, DeliveredSeq: delivered, ReadSeq: read}}}
}

func contact(r *pb.ContactRequest) *pb.SessionPayload {
	return &pb.SessionPayload{Payload: &pb.SessionPayload_ContactReq{ContactReq: r}}
}

func (c *client) chats() []*pb.ChatItem {
	c.t.Helper()
	res := c.do(&pb.SessionPayload{Payload: &pb.SessionPayload_GetChatsReq{GetChatsReq: &pb.GetChatsRequest{}}}).GetGetChatsRes()
	if !res.GetSuccess() {
		c.t.Fatalf("chats: %v", res)
	}
	return res.Chats
}

func (c *client) history(chat, before string, limit int32) *pb.GetMessagesResponse {
	c.t.Helper()
	return c.do(&pb.SessionPayload{Payload: &pb.SessionPayload_GetMessagesReq{GetMessagesReq: &pb.GetMessagesRequest{
		ChatId: chat, BeforeMessageId: before, Limit: limit}}}).GetGetMessagesRes()
}

func (c *client) search(query string) string {
	c.t.Helper()
	res := c.do(&pb.SessionPayload{Payload: &pb.SessionPayload_SearchUsersReq{SearchUsersReq: &pb.SearchUsersRequest{Query: query}}}).GetSearchUsersRes()
	names := []string{}
	for _, u := range res.GetUsers() {
		names = append(names, u.Username)
	}
	return res.GetQuery() + ":" + strings.Join(names, ",")
}

func check(t testing.TB, what string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

// signup проходить справжню реєстрацію; код сервер друкує в консоль, бо SMTP не налаштовано.
func (s *stack) signup(t testing.TB, username, name string) string {
	t.Helper()
	email := username + "@example.com"
	c := s.connect(t)
	if res := c.do(register(username, password, name, email)).GetRegisterRes(); !res.GetSuccess() || !res.VerificationRequired {
		t.Fatalf("register: %v", res)
	}
	code := regexp.MustCompile(regexp.QuoteMeta(email) + `: (\d{6})`).FindStringSubmatch(s.out.String())
	if code == nil {
		t.Fatal("no code in the console")
	}
	if res := c.do(verify(email, code[1])).GetVerifyEmailRes(); !res.GetSuccess() {
		t.Fatalf("verify: %v", res)
	}
	return email
}

func TestServer(t *testing.T) {
	s := startStack(t)
	root := t
	const direct, group = pb.ChatType_DIRECT, pb.ChatType_GROUP

	t.Run("registration", func(t *testing.T) {
		c := s.connect(t)
		for _, tc := range []struct {
			req  *pb.SessionPayload
			code pb.ErrorCode
		}{
			{register("a!", password, "X", "x@example.com"), pb.ErrorCode_INVALID_CREDENTIALS},
			{register("xxx", "short1", "X", "x@example.com"), pb.ErrorCode_PASSWORD_TOO_SHORT},
			{register("xxx", "onlyletters", "X", "x@example.com"), pb.ErrorCode_INVALID_CREDENTIALS},
			{register("xxx", password, "X", "not-an-email"), pb.ErrorCode_INVALID_EMAIL_FORMAT},
			{register("xxx", password, "#X", "x@example.com"), pb.ErrorCode_INVALID_CREDENTIALS},
		} {
			res := c.do(tc.req).GetRegisterRes()
			check(t, "code", res.GetErrorCode(), tc.code)
		}
		c.do(register("xxx", password, "X", "x@example.com"))
		check(t, "wrong code", c.do(verify("x@example.com", "000000")).GetVerifyEmailRes().GetMessage(), "Wrong code. Attempts left: 4")
		// Код дійсний лише в сесії, що почала реєстрацію
		check(t, "other session", s.connect(t).do(verify("x@example.com", "000000")).GetVerifyEmailRes().GetMessage(),
			"Code expired. Please register again")
	})

	alice, bob, carol := s.signup(t, "alice", "Аліса"), s.signup(t, "bob_1", "Bob"), s.signup(t, "carol", "Carol")
	a, a2, b := s.connect(t).login(alice), s.connect(t).login(alice), s.connect(t).login(strings.ToUpper(bob))
	c := s.connect(t)

	t.Run("login", func(t *testing.T) {
		check(t, "taken name", c.do(register("new", password, "аЛІСА", "n@example.com")).GetRegisterRes().GetErrorCode(), pb.ErrorCode_DISPLAY_NAME_TAKEN)
		check(t, "taken username", c.do(register("@ALICE", password, "New", "n@example.com")).GetRegisterRes().GetErrorCode(), pb.ErrorCode_USERNAME_TAKEN)
		check(t, "taken email", c.do(register("new", password, "New", alice)).GetRegisterRes().GetErrorCode(), pb.ErrorCode_USER_ALREADY_EXISTS)
		check(t, "wrong password", c.do(login(alice, "wrong")).GetLoginRes().GetErrorCode(), pb.ErrorCode_INVALID_CREDENTIALS)
		check(t, "unknown email", c.do(login("no@example.com", password)).GetLoginRes().GetErrorCode(), pb.ErrorCode_INVALID_CREDENTIALS)
		c.doError(&pb.SessionPayload{Payload: &pb.SessionPayload_GetProfileReq{GetProfileReq: &pb.GetProfileRequest{}}}, 401)
		res := c.do(login(carol, password)).GetLoginRes()
		check(t, "ice", res.GetIceServers()[0].GetUrls(), "[stun:stun.l.google.com:19302]")
		check(t, "names", res.DisplayName+res.Username, "Carolcarol")
		c.userID = res.UserId

		stranger := s.connect(t)
		c.wait(stranger.conn.Subscribe(prefix+"/session/unknown/res", 1, nil))
		stranger.sid = "unknown"
		stranger.doError(sendText("x", "x"), 401)
	})

	t.Run("search and contacts", func(t *testing.T) {
		for query, want := range map[string]string{"аліс": "аліс:", " @bo ": "@bo:bob_1", "@": "@:", "o": "o:bob_1,carol", "_": "_:bob_1", "%": "%:"} {
			check(t, query, a.search(query), want)
		}
		check(t, "Cyrillic", b.search("АЛІ"), "АЛІ:alice")

		add := func(name string) *pb.AddContactResponse {
			id := a.send(contact(&pb.ContactRequest{Action: &pb.ContactRequest_AddContact{AddContact: &pb.AddContactRequest{DisplayName: name}}}))
			other := a2.push(id).GetContactRes().GetAddContact() // отримують усі сесії
			res := a.push(id).GetContactRes().GetAddContact()
			check(t, "both sessions", res, other)
			return res
		}
		check(t, "unknown", add("nobody").GetMessage(), "User not found")
		check(t, "self", add("аліса").GetMessage(), "You cannot add yourself to contacts")
		if res := add(" BOB "); !res.GetSuccess() || res.Contact.Username != "bob_1" || !res.Contact.IsOnline {
			t.Fatalf("add: %v", res)
		}
		check(t, "duplicate", add("Bob").GetMessage(), "User is already in your contacts")
		check(t, "carol", add("Carol").GetSuccess(), true)
		list := func(limit, offset int32) *pb.GetContactsResponse {
			return a.do(contact(&pb.ContactRequest{Action: &pb.ContactRequest_GetContacts{GetContacts: &pb.GetContactsRequest{
				Limit: limit, Offset: offset}}})).GetContactRes().GetGetContacts()
		}
		check(t, "page", len(list(1, 0).Contacts), 1)
		check(t, "more", list(1, 0).HasMore, true)
		check(t, "all", len(list(0, 0).Contacts), 2)
		remove := func(id string) bool {
			return a.do(contact(&pb.ContactRequest{Action: &pb.ContactRequest_RemoveContact{RemoveContact: &pb.RemoveContactRequest{
				ContactId: id}}})).GetContactRes().GetRemoveContact().GetSuccess()
		}
		check(t, "remove", remove(c.userID), true)
		check(t, "remove again", remove(c.userID), false)
	})

	var chat string
	t.Run("dialog", func(t *testing.T) {
		check(t, "no dialog", a.do(dialog(direct, "", true, b.userID)).GetCreateDialogRes().GetErrorMessage(), "Chat not found")
		check(t, "self", a.do(dialog(direct, "", false, a.userID)).GetCreateDialogRes().GetErrorMessage(), "Direct chat requires exactly one peer")
		check(t, "unknown user", a.do(dialog(direct, "", false, uuid.NewString())).GetCreateDialogRes().GetErrorMessage(), "One or more participants not found")
		created := a.do(dialog(direct, "", false, b.userID)).GetCreateDialogRes()
		if !created.GetSuccess() {
			t.Fatalf("create: %v", created)
		}
		chat = created.Chat.ChatId
		check(t, "same dialog", b.do(dialog(direct, "", false, a.userID)).GetCreateDialogRes().GetChat().GetChatId(), chat)

		a.doError(sendText(chat, " \n"), 400)
		a.doError(sendText(chat, strings.Repeat("я", 4097)), 400)
		c.doError(sendText(chat, "hi"), 500) // не учасник
		for i := range 3 {
			res := a.do(sendText(chat, fmt.Sprintf("привіт 👋 %d", i))).GetSendMessageRes()
			for _, session := range []*client{a, a2, b} {
				m := session.push("").GetNewMessage().GetMessage()
				if m.GetId() != res.GetMessageId() || m.Seq != uint64(i+1) || m.SenderDisplayName != "Аліса" || m.Timestamp != res.CreatedAt {
					t.Fatalf("push: %v, response: %v", m, res)
				}
			}
		}
		item := b.chats()[0]
		check(t, "unread", []any{item.Name, item.LastMessage, item.UnreadCount, item.LastSeq, item.ReadSeq, item.PeerReadSeq, len(item.Participants)},
			[]any{"Аліса", "привіт 👋 2", 3, 3, 0, 3, 2})

		page := b.history(chat, "", 2)
		check(t, "newest page", []any{len(page.Messages), page.Messages[0].Seq, page.Messages[1].Seq, page.HasMore}, "[2 2 3 true]")
		page = b.history(chat, page.Messages[0].Id, 2)
		check(t, "older page", []any{len(page.Messages), page.Messages[0].Seq, page.HasMore}, "[1 1 false]")
		check(t, "stranger", len(c.history(chat, "", 0).Messages), 0)
	})

	t.Run("cursors", func(t *testing.T) {
		b.send(readTo(chat, 3, 1))
		for _, session := range []*client{a, a2} {
			m := session.push("push-cursor").GetCursorUpdated()
			check(t, "cursor", []any{m.GetUserId() == b.userID, m.GetDeliveredSeq(), m.GetReadSeq()}, "[true 3 1]")
		}
		b.send(readTo(chat, 1, 1)) // назад не рухається
		b.send(readTo(chat, 0, 1<<63))
		m := a.push("push-cursor").GetCursorUpdated()
		check(t, "clamped", []any{m.GetDeliveredSeq(), m.GetReadSeq()}, "[3 3]")
		a2.push("push-cursor")
		b.quiet("push-cursor")
		check(t, "read", b.chats()[0].UnreadCount, 0)
		check(t, "peer", a.chats()[0].PeerReadSeq, 3)
	})

	t.Run("typing", func(t *testing.T) {
		typing := func(on bool) *pb.SessionPayload {
			return &pb.SessionPayload{Payload: &pb.SessionPayload_Typing{Typing: &pb.TypingEvent{ChatId: chat, UserId: c.userID, IsTyping: on}}}
		}
		for _, on := range []bool{true, false} {
			a.send(typing(on))
			m := b.push("push-typing").GetTyping()
			check(t, "typing", []any{m.GetChatId() == chat, m.GetUserId() == a.userID, m.GetIsTyping()}, []any{true, true, on})
		}
		c.send(typing(true)) // не учасник
		for _, session := range []*client{a, a2, b} {
			session.quiet("push-typing")
		}
	})

	t.Run("delete dialog", func(t *testing.T) {
		del := func(c *client, id string) *pb.DeleteDialogResponse {
			return c.do(&pb.SessionPayload{Payload: &pb.SessionPayload_DeleteDialogReq{DeleteDialogReq: &pb.DeleteDialogRequest{ChatId: id}}}).GetDeleteDialogRes()
		}
		check(t, "stranger", del(c, chat).GetErrorMessage(), "Dialog not found")
		check(t, "deleted", del(a, chat).GetSuccess(), true)
		check(t, "other session", a2.push("push-chat-removed").GetChatRemoved().GetChatId(), chat)
		check(t, "hidden", len(a.chats()), 0)
		check(t, "peer keeps it", len(b.chats()), 1)
		check(t, "existing only", a.do(dialog(direct, "", true, b.userID)).GetCreateDialogRes().GetErrorMessage(), "Chat not found")
		b.do(sendText(chat, "ще тут?"))
		for _, session := range []*client{a, a2, b} {
			session.push("")
		}
		check(t, "back", a.chats()[0].LastMessage, "ще тут?")
		check(t, "only new", len(a.history(chat, "", 0).Messages), 1)
		check(t, "peer history", len(b.history(chat, "", 0).Messages), 4)
		del(a, chat)
		a2.push("push-chat-removed")
		check(t, "reopened", a.do(dialog(direct, "", false, b.userID)).GetCreateDialogRes().GetChat().GetChatId(), chat)
		check(t, "empty", []any{len(a.chats()), a.chats()[0].LastMessage}, "[1 ]")
	})

	t.Run("group", func(t *testing.T) {
		check(t, "no name", a.do(dialog(group, " ", false, b.userID)).GetCreateDialogRes().GetErrorMessage(), "Group name must be 1-64 characters long")
		check(t, "no members", a.do(dialog(group, "G", false)).GetCreateDialogRes().GetErrorMessage(), "Select at least one member")
		room := a.do(dialog(group, " Група ", false, b.userID, b.userID)).GetCreateDialogRes().GetChat()
		check(t, "room", []any{room.GetName(), room.GetType(), len(room.GetParticipants())}, "[Група GROUP 2]")
		for _, session := range []*client{a2, b} {
			check(t, "push", session.push("push-chat").GetChatCreated().GetChat().GetChatId(), room.ChatId)
		}
		a.quiet("push-chat")

		add := func(c *client, id string) *pb.AddGroupMemberResponse {
			return c.do(&pb.SessionPayload{Payload: &pb.SessionPayload_AddGroupMemberReq{AddGroupMemberReq: &pb.AddGroupMemberRequest{
				ChatId: room.ChatId, UserId: id}}}).GetAddGroupMemberRes()
		}
		check(t, "stranger", add(c, c.userID).GetErrorMessage(), "Room not found")
		check(t, "add", add(a, c.userID).GetSuccess(), true)
		check(t, "again", add(a, c.userID).GetErrorMessage(), "User is already in this room")
		joined := b.push("push-member-joined").GetMemberJoined()
		check(t, "joined", []any{joined.GetUser().GetUsername(), joined.GetSystemMessage().GetText(), joined.GetSystemMessage().GetIsSystem(), len(joined.GetParticipants())},
			"[carol Carol (@carol) joined the room true 3]")
		item := c.push("push-chat").GetChatCreated().GetChat()
		check(t, "new member", []any{item.GetName(), item.GetUnreadCount(), item.GetLastSeq(), item.GetReadSeq()}, "[Група 1 1 0]")
		check(t, "same in the list", []any{c.chats()[0].UnreadCount, c.chats()[0].LastSeq}, "[1 1]")

		leave := func(c *client, id string) *pb.LeaveGroupResponse {
			return c.do(&pb.SessionPayload{Payload: &pb.SessionPayload_LeaveGroupReq{LeaveGroupReq: &pb.LeaveGroupRequest{ChatId: id}}}).GetLeaveGroupRes()
		}
		check(t, "direct", leave(a, chat).GetErrorMessage(), "Only group chats can be left")
		check(t, "leave", leave(c, room.ChatId).GetSuccess(), true)
		left := b.push("push-member-left").GetMemberLeft()
		check(t, "left", []any{left.GetSystemMessage().GetText(), left.GetSystemMessage().GetSeq(), len(left.GetParticipants())}, "[Carol left the group 2 2]")
		check(t, "not a member", leave(c, room.ChatId).GetErrorMessage(), "You are not a member of this group")
		leave(a, room.ChatId)
		a2.push("push-chat-removed")
		check(t, "last one", leave(b, room.ChatId).GetSuccess(), true)
		check(t, "deleted", leave(b, room.ChatId).GetErrorMessage(), "Chat not found")
	})

	t.Run("profile and users", func(t *testing.T) {
		rename := func(name string) *pb.ProfileResponse {
			return b.do(&pb.SessionPayload{Payload: &pb.SessionPayload_UpdateProfileReq{UpdateProfileReq: &pb.UpdateProfileRequest{DisplayName: name}}}).GetProfileRes()
		}
		check(t, "taken", rename("аліса").GetErrorMessage(), "Display name is already taken")
		check(t, "long", rename(strings.Repeat("x", 51)).GetErrorMessage(), "Display name is too long (max 50 characters)")
		check(t, "renamed", rename(" Боб ").GetProfile().GetDisplayName(), "Боб")
		check(t, "push", a.push("push-profile").GetProfileUpdated().GetDisplayName(), "Боб")
		b.quiet("push-profile")
		check(t, "email", b.do(&pb.SessionPayload{Payload: &pb.SessionPayload_GetProfileReq{GetProfileReq: &pb.GetProfileRequest{}}}).
			GetProfileRes().GetProfile().GetEmail(), bob)
		users := a.do(&pb.SessionPayload{Payload: &pb.SessionPayload_GetUsersReq{GetUsersReq: &pb.GetUsersRequest{
			UserIds: []string{b.userID, c.userID}}}}).GetGetUsersRes().GetUsers()
		names := []string{users[0].DisplayName, users[1].DisplayName}
		slices.Sort(names)
		check(t, "users", names, "[Carol Боб]")
	})

	t.Run("secret chat", func(t *testing.T) {
		id, key := uuid.NewString(), make([]byte, 32)
		offer := func(to, sdp string) *pb.SessionPayload {
			return &pb.SessionPayload{Payload: &pb.SessionPayload_SecretChatOffer{SecretChatOffer: &pb.SecretChatOffer{
				SessionId: id, SenderId: "eve", SenderName: "Eve", SdpOffer: sdp, EphemeralPubKey: key, RecipientId: to}}}
		}
		b.doError(offer(b.userID, "sdp"), 400)
		b.doError(offer(a.userID, strings.Repeat("x", 40000)), 400)
		b.send(offer(uuid.NewString(), "sdp"))
		check(t, "offline", b.push("push-secret-reject").GetSecretChatReject().GetReason(), "offline")
		b.send(offer(a.userID, "sdp"))
		for _, session := range []*client{a, a2} {
			m := session.push("push-secret-offer").GetSecretChatOffer()
			check(t, "offer", []any{m.GetSenderId() == b.userID, m.GetSenderName(), m.GetSdpOffer()}, "[true Боб sdp]")
		}
		a.send(&pb.SessionPayload{Payload: &pb.SessionPayload_SecretChatAnswer{SecretChatAnswer: &pb.SecretChatAnswer{
			SessionId: id, SdpAnswer: "answer", EphemeralPubKey: key, RecipientId: b.userID}}})
		check(t, "answer", b.push("push-secret-answer").GetSecretChatAnswer().GetSdpAnswer(), "answer")
		check(t, "dismissed", a2.push("push-secret-close").GetSecretChatClose().GetReason(), "answered on another device")
		b.send(&pb.SessionPayload{Payload: &pb.SessionPayload_SecretChatClose{SecretChatClose: &pb.SecretChatClose{
			SessionId: id, Reason: strings.Repeat("ї", 500), RecipientId: a.userID}}})
		check(t, "reason", len([]rune(a.push("push-secret-close").GetSecretChatClose().GetReason())), 100)
	})

	t.Run("presence", func(t *testing.T) {
		online := func(want bool) {
			t.Helper()
			for {
				if p := a.push("push-presence").GetPresence(); p.GetUserId() == b.userID && p.GetIsOnline() == want {
					return
				}
			}
		}
		b.send(&pb.SessionPayload{Payload: &pb.SessionPayload_LogoutReq{LogoutReq: &pb.LogoutRequest{}}})
		online(false)
		b.doError(&pb.SessionPayload{Payload: &pb.SessionPayload_GetProfileReq{GetProfileReq: &pb.GetProfileRequest{}}}, 401)
		b = s.connect(root).login(bob) // потрібен і наступному підтесту
		online(true)
	})

	// Останні перед burst: завершують сесії Carol, а їй інші підтести не потрібні
	t.Run("password", func(t *testing.T) {
		pass := func(c *client, p *pb.SessionPayload) *pb.PasswordResponse {
			t.Helper()
			return c.do(p).GetPasswordRes()
		}
		change := func(current, next string) *pb.SessionPayload {
			return &pb.SessionPayload{Payload: &pb.SessionPayload_ChangePasswordReq{ChangePasswordReq: &pb.ChangePasswordRequest{
				CurrentPassword: current, NewPassword: next}}}
		}
		ask := func(email string) *pb.SessionPayload {
			return &pb.SessionPayload{Payload: &pb.SessionPayload_RequestPasswordResetReq{RequestPasswordResetReq: &pb.RequestPasswordResetRequest{Email: email}}}
		}
		reset := func(email, code, next string) *pb.SessionPayload {
			return &pb.SessionPayload{Payload: &pb.SessionPayload_ResetPasswordReq{ResetPasswordReq: &pb.ResetPasswordRequest{
				Email: email, Code: code, NewPassword: next}}}
		}
		getProfile := &pb.SessionPayload{Payload: &pb.SessionPayload_GetProfileReq{GetProfileReq: &pb.GetProfileRequest{}}}
		const second, third = "Changed-pass2", "Restored-pass3"

		other, guest := s.connect(t).login(carol), s.connect(t)
		check(t, "wrong current", pass(c, change("wrong", second)).GetMessage(), "Current password is wrong")
		check(t, "weak", pass(c, change(password, "short1")).GetErrorCode(), pb.ErrorCode_PASSWORD_TOO_SHORT)
		check(t, "same", pass(c, change(password, password)).GetMessage(), "The new password must be different")
		guest.doError(change(password, second), 401)
		check(t, "change", pass(c, change(password, second)).GetSuccess(), true)
		check(t, "this session stays", c.do(getProfile).GetProfileRes().GetSuccess(), true)
		time.Sleep(200 * time.Millisecond) // інший екземпляр дізнається через Redis
		other.doError(getProfile, 401)

		// Ліміт входів: 5 невдалих, далі не допоможе і правильний пароль
		check(t, "old password", guest.do(login(carol, password)).GetLoginRes().GetErrorCode(), pb.ErrorCode_INVALID_CREDENTIALS)
		check(t, "success resets the counter", guest.do(login(carol, second)).GetLoginRes().GetSuccess(), true)
		for range 5 {
			check(t, "wrong", s.connect(t).do(login(carol, "wrong")).GetLoginRes().GetErrorCode(), pb.ErrorCode_INVALID_CREDENTIALS)
		}
		locked := s.connect(t)
		res := locked.do(login(strings.ToUpper(carol), second)).GetLoginRes()
		check(t, "locked", []any{res.GetErrorCode(), res.GetMessage()}, "[TOO_MANY_ATTEMPTS Too many wrong passwords. Try again in 10 min]")

		known, unknown := pass(locked, ask(carol)), pass(locked, ask("no@example.com"))
		check(t, "same answer", []any{known.GetSuccess(), known.GetMessage()}, []any{true, unknown.GetMessage()})
		var code []string
		for deadline := time.Now().Add(wait); code == nil && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			code = regexp.MustCompile(`Password reset code for ` + regexp.QuoteMeta(carol) + `: (\d{6})`).FindStringSubmatch(s.out.String())
		}
		if code == nil {
			t.Fatal("no reset code in the console")
		}
		check(t, "wrong code", pass(locked, reset(carol, "000000", third)).GetMessage(), "Wrong code. Attempts left: 4")
		check(t, "wrong code, unknown email", pass(locked, reset("no@example.com", "000000", third)).GetMessage(), "Wrong code. Attempts left: 4")
		check(t, "other session", pass(guest, reset(carol, code[1], third)).GetMessage(), "Code expired. Request a new one")
		check(t, "reset", pass(locked, reset(carol, code[1], third)).GetSuccess(), true)
		check(t, "once", pass(locked, reset(carol, code[1], third)).GetMessage(), "Code expired. Request a new one")
		time.Sleep(200 * time.Millisecond)
		c.doError(getProfile, 401)
		check(t, "unlocked", locked.do(login(carol, third)).GetLoginRes().GetSuccess(), true)
		for _, secret := range []string{second, third} {
			if strings.Contains(s.out.String(), secret) {
				t.Error("the log contains a password")
			}
		}
	})

	t.Run("burst", func(t *testing.T) {
		const n = 60
		for i := range n {
			a.send(sendText(chat, fmt.Sprint(i)))
		}
		seqs, texts := map[uint64]bool{}, []string{}
		for range n {
			m := b.push("").GetNewMessage().GetMessage()
			seqs[m.GetSeq()] = true
			texts = append(texts, m.GetText())
		}
		check(t, "unique seq", len(seqs), n)
		if len(s.cmds) == 1 && os.Getenv("E2E_SERVER") == "" { // один екземпляр зберігає порядок
			for i, text := range texts {
				check(t, "order", text, i)
			}
		}
	})

	if errors := regexp.MustCompile(`(?m)^ERROR .*`).FindAllString(s.out.String(), -1); os.Getenv("E2E_SERVER") == "" {
		for _, e := range errors {
			if !strings.Contains(e, "sender is not a participant") {
				t.Errorf("unexpected log: %s", e)
			}
		}
	}
	for _, secret := range []string{"привіт", password, "ще тут"} {
		if strings.Contains(s.out.String(), secret) {
			t.Errorf("the log contains %q", secret)
		}
	}
}

func TestGracefulShutdown(t *testing.T) {
	if os.Getenv("E2E_SERVER") != "" || os.PathSeparator == '\\' {
		t.Skip("needs SIGTERM")
	}
	s := startStack(t)
	must(t, s.cmds[0].Process.Signal(syscall.SIGTERM))
	done := make(chan error, 1)
	go func() { done <- s.cmds[0].Wait() }()
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(wait):
		t.Fatal("did not stop")
	}
}
