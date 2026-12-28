package chat

import (
	"context"
	"math"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"termigram-server/internal/db"
	"termigram-server/pb"
)

// SQL-умова: повідомлення m не видалене для користувача ?
const notCleared = `NOT EXISTS (SELECT 1 FROM chat_clears cc
	WHERE cc."chatId" = m."chatId" AND cc."userId" = ? AND m."createdAt" <= cc."clearedAt")`

// room — чат з усіма учасниками.
type room struct {
	*db.Chat
	members []db.ChatMember
}

// loadRoom повертає nil, якщо чату немає.
func loadRoom(ctx context.Context, d bun.IDB, chatID string) (*room, error) {
	var members []db.ChatMember
	err := d.NewSelect().Model(&members).Relation("Chat").Relation("User", db.PublicUser).Where(`cm."chatId" = ?`, chatID).Scan(ctx)
	if err != nil || len(members) == 0 {
		return nil, err
	}
	return &room{members[0].Chat, members}, nil
}

func (r *room) member(userID string) *db.User {
	for _, m := range r.members {
		if m.UserID == userID {
			return m.User
		}
	}
	return nil
}

func (r *room) userIDs() []string {
	ids := make([]string, len(r.members))
	for i, m := range r.members {
		ids[i] = m.UserID
	}
	return ids
}

func loadUsers(ctx context.Context, d bun.IDB, ids []string) (users []db.User, err error) {
	if len(ids) == 0 {
		return nil, nil
	}
	err = db.PublicUser(d.NewSelect().Model(&users)).Where("u.id IN (?)", bun.List(ids)).Scan(ctx)
	return users, err
}

func messageProto(m *db.Message, senderName string) *pb.Message {
	return &pb.Message{
		Id: m.ID, ChatId: m.ChatID, SenderId: m.SenderID, SenderDisplayName: senderName, Text: m.Text,
		Timestamp: m.CreatedAt.UnixMilli(), Seq: uint64(m.Seq), IsSystem: m.IsSystem,
	}
}

// storeMessage зберігає повідомлення під наступним номером чату: +1 до chats.last_seq і один INSERT.
// Звичайне повідомлення заодно рухає курсори відправника. Запити ті самі, що й у сервері на NestJS.
func storeMessage(ctx context.Context, d bun.IDB, chatID, senderID, text string, isSystem bool) (*db.Message, error) {
	m := &db.Message{ID: uuid.NewString(), ChatID: chatID, SenderID: senderID, Text: text, IsSystem: isSystem, CreatedAt: db.Now()}
	if db.IsPostgres(d) {
		// Один запит: одна поїздка до БД, а рядок чату заблоковано якнайменше
		err := d.NewRaw(`WITH room AS (
				UPDATE chats SET last_seq = last_seq + 1 WHERE id = ?0 RETURNING last_seq
			), saved AS (
				INSERT INTO messages (id, "chatId", "senderId", text, "isSystem", "createdAt", seq)
				SELECT ?1, ?0, ?2, ?3, ?4, ?5, last_seq FROM room
			), sender AS (
				UPDATE chat_users SET last_delivered_seq = room.last_seq, last_read_seq = room.last_seq
				FROM room WHERE "chatId" = ?0 AND "userId" = ?2 AND NOT ?4
			)
			SELECT last_seq FROM room`, chatID, m.ID, senderID, text, isSystem, m.CreatedAt).Scan(ctx, &m.Seq)
		return m, err
	}
	// Без транзакції збій посередині лишить щонайгірше пропущений номер, а це нешкідливо
	if err := d.NewRaw(`UPDATE chats SET last_seq = last_seq + 1 WHERE id = ? RETURNING last_seq`, chatID).Scan(ctx, &m.Seq); err != nil {
		return nil, err
	}
	if _, err := d.NewInsert().Model(m).Exec(ctx); err != nil {
		return nil, err
	}
	if !isSystem {
		if err := advance(ctx, d, chatID, senderID, m.Seq, m.Seq); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// advance пересуває курсори вперед; менше значення нічого не змінює.
func advance(ctx context.Context, d bun.IDB, chatID, userID string, delivered, read int64) error {
	greatest := bun.Safe("MAX")
	if db.IsPostgres(d) {
		greatest = "GREATEST"
	}
	_, err := d.NewUpdate().Model((*db.ChatMember)(nil)).
		Set("last_delivered_seq = ?(last_delivered_seq, ?)", greatest, delivered).
		Set("last_read_seq = ?(last_read_seq, ?)", greatest, read).
		Where(`"chatId" = ?`, chatID).Where(`"userId" = ?`, userID).Exec(ctx)
	return err
}

// applyView заповнює те, що бачить userID: власні непрочитані і найдальші курсори інших учасників.
func applyView(item *pb.ChatItem, lastSeq int64, members []db.ChatMember, userID string) {
	var read, peerDelivered, peerRead int64
	for _, m := range members {
		if m.UserID == userID {
			read = m.LastReadSeq
		} else {
			peerDelivered, peerRead = max(peerDelivered, m.LastDeliveredSeq), max(peerRead, m.LastReadSeq)
		}
	}
	item.LastSeq, item.ReadSeq = uint64(lastSeq), uint64(read)
	item.UnreadCount = int32(min(max(0, lastSeq-read), math.MaxInt32))
	item.PeerDeliveredSeq, item.PeerReadSeq = uint64(peerDelivered), uint64(peerRead)
}

type cursorMove struct {
	delivered, read int64
	readMoved       bool
	affected        []string // учасники, для чиїх галочок щось змінилося; можливі повтори
}

const toEnd = math.MaxInt64

// moveCursor пересуває курсори учасника вперед. nil — він не учасник або нічого не змінилося.
func moveCursor(ctx context.Context, d bun.IDB, chatID, userID string, delivered, read int64) (*cursorMove, error) {
	var members []db.ChatMember
	err := d.NewSelect().Model(&members).Relation("Chat", func(q *bun.SelectQuery) *bun.SelectQuery { return q.Column("last_seq") }).
		Where(`cm."chatId" = ?`, chatID).Scan(ctx)
	if err != nil || len(members) == 0 {
		return nil, err
	}
	move := planMove(members, userID, members[0].Chat.LastSeq, delivered, read)
	if move == nil {
		return nil, nil
	}
	return move, advance(ctx, d, chatID, userID, move.delivered, move.read)
}

func planMove(members []db.ChatMember, userID string, last, delivered, read int64) *cursorMove {
	var me *db.ChatMember
	var others []db.ChatMember
	for i, m := range members {
		if m.UserID == userID {
			me = &members[i]
		} else {
			others = append(others, m)
		}
	}
	if me == nil {
		return nil
	}
	// Далі за останнє повідомлення курсор не ставимо: інакше майбутні вважалися б прочитаними
	move := &cursorMove{read: max(me.LastReadSeq, min(read, last))}
	move.delivered = max(me.LastDeliveredSeq, move.read, min(delivered, last))
	move.readMoved = move.read > me.LastReadSeq
	deliveredMoved := move.delivered > me.LastDeliveredSeq
	if !move.readMoved && !deliveredMoved {
		return nil
	}

	// Галочку визначає найдальший курсор серед інших. Якщо ще хтось уже дійшов не менш далеко,
	// нове бачить лише він; якщо таких двоє — ніхто. Відправник завжди в кінці чату, тож
	// зазвичай сповіщення отримує тільки він.
	notify := func(seq int64, of func(db.ChatMember) int64) {
		var ahead []db.ChatMember
		for _, m := range others {
			if of(m) >= seq {
				ahead = append(ahead, m)
			}
		}
		if len(ahead) >= 2 {
			return
		}
		if len(ahead) == 0 {
			ahead = others
		}
		for _, m := range ahead {
			move.affected = append(move.affected, m.UserID)
		}
	}
	if move.readMoved {
		notify(move.read, func(m db.ChatMember) int64 { return m.LastReadSeq })
	}
	if deliveredMoved {
		notify(move.delivered, func(m db.ChatMember) int64 { return m.LastDeliveredSeq })
	}
	return move
}
