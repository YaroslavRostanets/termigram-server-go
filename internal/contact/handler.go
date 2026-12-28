// Package contact — список контактів користувача.
package contact

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"termigram-server/internal/db"
	"termigram-server/internal/logger"
	"termigram-server/internal/messenger"
	"termigram-server/internal/session"
	"termigram-server/internal/text"
	"termigram-server/pb"
)

type Handler struct {
	db        *bun.DB
	sessions  *session.Service
	messenger *messenger.Service
}

func NewHandler(d *bun.DB, sessions *session.Service, m *messenger.Service) *Handler {
	return &Handler{db: d, sessions: sessions, messenger: m}
}

func (h *Handler) Handle(ctx context.Context, r messenger.Request, req *pb.ContactRequest) {
	userID := h.sessions.User(r.SessionID)
	if userID == "" {
		h.messenger.Error(r, 401, "Not logged in")
		return
	}
	res := &pb.ContactResponse{}
	payload := &pb.ServerPayload{Payload: &pb.ServerPayload_ContactRes{ContactRes: res}}
	var err error
	switch action := req.GetAction().(type) {
	case *pb.ContactRequest_GetContacts:
		var list *pb.GetContactsResponse
		if list, err = h.list(ctx, userID, action.GetContacts); err == nil {
			res.Action = &pb.ContactResponse_GetContacts{GetContacts: list}
			h.messenger.Reply(r, payload)
			return
		}
	case *pb.ContactRequest_AddContact:
		var added *pb.AddContactResponse
		added, err = h.add(ctx, userID, action.AddContact.GetDisplayName())
		res.Action = &pb.ContactResponse_AddContact{AddContact: added}
	case *pb.ContactRequest_RemoveContact:
		var removed *pb.RemoveContactResponse
		removed, err = h.remove(ctx, userID, action.RemoveContact.GetContactId())
		res.Action = &pb.ContactResponse_RemoveContact{RemoveContact: removed}
	default:
		return // update_contact сервер не підтримує
	}
	if err != nil {
		logger.Error("[Contact] Request failed: %v", err)
		h.messenger.Error(r, 500, "Failed to update contacts")
		return
	}
	// Додавання і видалення отримують усі сесії користувача
	h.messenger.Push([]string{userID}, messenger.Push{RequestID: r.RequestID, Payload: payload})
}

func (h *Handler) item(u *db.User) *pb.ContactItem {
	return &pb.ContactItem{UserId: u.ID, Username: u.Username, DisplayName: u.DisplayName, IsOnline: h.sessions.Online(u.ID)}
}

// Найновіші першими: щойно доданий контакт стає на початок і не зсуває offset клієнта.
func (h *Handler) list(ctx context.Context, userID string, req *pb.GetContactsRequest) (*pb.GetContactsResponse, error) {
	limit, offset := db.Page(req.GetLimit(), req.GetOffset())
	var rows []db.Contact
	err := h.db.NewSelect().Model(&rows).Relation("User", db.PublicUser).Where(`ct."ownerId" = ?`, userID).
		OrderExpr(`ct."createdAt" DESC, ct.id DESC`).Limit(limit + 1).Offset(offset).Scan(ctx)
	if err != nil {
		return nil, err
	}
	res := &pb.GetContactsResponse{}
	rows, res.HasMore = db.SplitPage(rows, limit)
	for _, c := range rows {
		res.Contacts = append(res.Contacts, h.item(c.User))
	}
	return res, nil
}

// add шукає користувача за точним displayName без урахування регістру.
func (h *Handler) add(ctx context.Context, userID, displayName string) (*pb.AddContactResponse, error) {
	fail := func(message string) (*pb.AddContactResponse, error) {
		return &pb.AddContactResponse{Message: message}, nil
	}
	if text.Trim(displayName) == "" {
		return fail("Display name is required")
	}
	var found []db.User
	err := db.PublicUser(h.db.NewSelect().Model(&found)).Where(`"displayNameNorm" = ?`, text.NormalizeDisplayName(displayName)).Scan(ctx)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return fail("User not found")
	}
	user := &found[0]
	if user.ID == userID {
		return fail("You cannot add yourself to contacts")
	}
	added, err := db.Affected(h.db.NewInsert().Model(&db.Contact{ID: uuid.NewString(), OwnerID: userID, ContactID: user.ID, CreatedAt: db.Now()}).
		On(`CONFLICT ("ownerId", "contactId") DO NOTHING`).Exec(ctx))
	if err != nil {
		return nil, err
	}
	if added == 0 {
		return fail("User is already in your contacts")
	}
	return &pb.AddContactResponse{Success: true, Message: "Contact added successfully", Contact: h.item(user)}, nil
}

func (h *Handler) remove(ctx context.Context, userID, contactID string) (*pb.RemoveContactResponse, error) {
	res := &pb.RemoveContactResponse{ContactId: contactID, Message: "Contact ID is required"}
	if contactID == "" {
		return res, nil
	}
	n, err := db.Affected(h.db.NewDelete().Model((*db.Contact)(nil)).Where(`"ownerId" = ?`, userID).Where(`"contactId" = ?`, contactID).Exec(ctx))
	res.Message = "Contact not found"
	if n > 0 {
		res.Success, res.Message = true, "Contact removed successfully"
	}
	return res, err
}
