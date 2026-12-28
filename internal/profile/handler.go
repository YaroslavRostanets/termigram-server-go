// Package profile — власний профіль. Username незмінний: його задає лише реєстрація.
package profile

import (
	"context"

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

func (h *Handler) reply(r messenger.Request, profile *pb.Profile, errorMessage string) {
	h.messenger.Reply(r, &pb.ServerPayload{Payload: &pb.ServerPayload_ProfileRes{ProfileRes: &pb.ProfileResponse{
		Success: errorMessage == "", ErrorMessage: errorMessage, Profile: profile}}})
}

func (h *Handler) load(ctx context.Context, userID string) (*pb.Profile, error) {
	u := &db.User{}
	if err := h.db.NewSelect().Model(u).Column("id", "displayName", "username", "email").Where("id = ?", userID).Scan(ctx); err != nil {
		return nil, err
	}
	// email отримує лише сам власник
	return &pb.Profile{UserId: u.ID, DisplayName: u.DisplayName, Username: u.Username, Email: u.Email}, nil
}

func (h *Handler) Get(ctx context.Context, r messenger.Request) {
	userID := h.sessions.User(r.SessionID)
	if userID == "" {
		h.messenger.Error(r, 401, "Not logged in")
		return
	}
	profile, err := h.load(ctx, userID)
	if err != nil {
		logger.Error("[Profile] Error loading profile: %v", err)
		h.messenger.Error(r, 500, "Failed to load the profile")
		return
	}
	h.reply(r, profile, "")
}

func (h *Handler) Update(ctx context.Context, r messenger.Request, req *pb.UpdateProfileRequest) {
	userID := h.sessions.User(r.SessionID)
	if userID == "" {
		h.messenger.Error(r, 401, "Not logged in")
		return
	}
	profile, changed, invalid, err := h.update(ctx, userID, text.Trim(req.GetDisplayName()))
	if err != nil {
		logger.Error("[Profile] Error updating profile: %v", err)
		h.messenger.Error(r, 500, "Failed to update the profile")
		return
	}
	h.reply(r, profile, invalid)
	if !changed {
		return
	}
	audience, err := h.messenger.Audience(ctx, userID)
	if err != nil {
		logger.Error("[Profile] Error announcing profile: %v", err)
		return
	}
	// Співрозмовникам і власним іншим сесіям: лише публічні поля
	h.messenger.Push(append(audience, userID), messenger.Push{RequestID: "push-profile", ExceptSession: r.SessionID,
		Payload: &pb.ServerPayload{Payload: &pb.ServerPayload_ProfileUpdated{ProfileUpdated: &pb.ProfileUpdatedNotification{
			UserId: userID, DisplayName: profile.DisplayName, Username: profile.Username}}}})
}

func (h *Handler) update(ctx context.Context, userID, name string) (profile *pb.Profile, changed bool, invalid string, err error) {
	if profile, err = h.load(ctx, userID); err != nil {
		return
	}
	if invalid = text.ValidateDisplayName(name); invalid != "" || name == profile.DisplayName {
		return
	}
	const taken = "Display name is already taken"
	norm := text.NormalizeDisplayName(name)
	used, err := h.db.NewSelect().Model((*db.User)(nil)).Where(`"displayNameNorm" = ?`, norm).Where("id <> ?", userID).Exists(ctx)
	if err != nil {
		return nil, false, "", err
	}
	if used {
		return profile, false, taken, nil
	}
	_, err = h.db.NewUpdate().Model(&db.User{ID: userID, DisplayName: name, DisplayNameNorm: norm, UpdatedAt: db.Now()}).
		Column("displayName", "displayNameNorm", "updatedAt").WherePK().Exec(ctx)
	if db.IsUniqueViolation(err) {
		return profile, false, taken, nil
	}
	if err != nil {
		return nil, false, "", err
	}
	profile.DisplayName = name
	return profile, true, "", nil
}
