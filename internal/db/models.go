package db

import (
	"database/sql/driver"
	"fmt"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/schema"
)

// Time — дата в UTC з точністю до мілісекунди. В обох базах зберігається так само, як у TypeORM:
// SQLite порівнює дати як рядки, тож формат має збігатися.
type Time struct{ time.Time }

const timeFormat = "2006-01-02 15:04:05.000"

var (
	_ schema.QueryAppender = Time{}
	_ driver.Valuer        = Time{}
)

func Now() Time { return Time{time.Now().UTC().Truncate(time.Millisecond)} }

func (t Time) Add(d time.Duration) Time { return Time{t.Time.Add(d)} }

func (t Time) Value() (driver.Value, error) {
	if t.IsZero() {
		return nil, nil
	}
	return t.UTC().Format(timeFormat), nil
}

func (t Time) AppendQuery(_ schema.QueryGen, b []byte) ([]byte, error) {
	if t.IsZero() {
		return append(b, "NULL"...), nil
	}
	return t.UTC().AppendFormat(b, "'"+timeFormat+"'"), nil
}

func (t *Time) Scan(v any) error {
	switch v := v.(type) {
	case nil:
		t.Time = time.Time{}
		return nil
	case time.Time:
		t.Time = v.UTC()
		return nil
	case []byte:
		return t.Scan(string(v))
	case string:
		for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05", time.RFC3339, "2006-01-02 15:04:05Z07:00"} {
			if parsed, err := time.Parse(layout, v); err == nil { // дробові секунди Parse приймає завжди
				t.Time = parsed.UTC()
				return nil
			}
		}
	}
	return fmt.Errorf("cannot read %T as a date", v)
}

type User struct {
	bun.BaseModel `bun:"table:users,alias:u"`

	ID              string `bun:"id,pk"`
	Username        string `bun:"username"` // завжди в нижньому регістрі
	Email           string `bun:"email"`    // для входу; бачить лише сам власник
	PasswordHash    string `bun:"passwordHash"`
	DisplayName     string `bun:"displayName"`
	DisplayNameNorm string `bun:"displayNameNorm,nullzero"` // text.NormalizeDisplayName: унікальність і пошук
	IsVerified      bool   `bun:"isVerified"`
	CreatedAt       Time   `bun:"createdAt"`
	UpdatedAt       Time   `bun:"updatedAt"`
}

type Session struct {
	bun.BaseModel `bun:"table:sessions,alias:s"`

	ID        string `bun:"id,pk"`
	UserID    string `bun:"userId,nullzero"`
	IsOnline  bool   `bun:"isOnline"`
	LastSeen  Time   `bun:"lastSeen"`
	CreatedAt Time   `bun:"createdAt"`
	UpdatedAt Time   `bun:"updatedAt"`
}

// RefreshToken — збережений вхід на пристрої. Самого токена тут немає: з бази його не відновити.
type RefreshToken struct {
	bun.BaseModel `bun:"table:refresh_tokens,alias:rt"`

	TokenHash string `bun:"tokenHash,pk"` // sha256, hex
	UserID    string `bun:"userId"`
	ExpiresAt Time   `bun:"expiresAt"`
}

// ServerIdentity — один рядок з id = 1.
type ServerIdentity struct {
	bun.BaseModel `bun:"table:server_identity,alias:si"`

	ID         int64  `bun:"id,pk"`
	PrivateKey string `bun:"privateKey"` // Ed25519, PKCS#8 DER у base64
}

type Chat struct {
	bun.BaseModel `bun:"table:chats,alias:c"`

	ID        string `bun:"id,pk"`
	Title     string `bun:"title,nullzero"` // лише в групи
	IsGroup   bool   `bun:"isGroup"`
	LastSeq   int64  `bun:"last_seq"` // seq останнього повідомлення
	CreatedAt Time   `bun:"createdAt"`
	UpdatedAt Time   `bun:"updatedAt"`
}

// ChatMember — учасник чату і його курсори. Курсор — seq останнього доставленого чи прочитаного
// повідомлення: усі попередні теж доставлені чи прочитані. Рухається лише вперед.
type ChatMember struct {
	bun.BaseModel `bun:"table:chat_users,alias:cm"`

	ChatID           string `bun:"chatId,pk"`
	UserID           string `bun:"userId,pk"`
	LastDeliveredSeq int64  `bun:"last_delivered_seq"`
	LastReadSeq      int64  `bun:"last_read_seq"`

	Chat *Chat `bun:"rel:belongs-to,join:chatId=id"`
	User *User `bun:"rel:belongs-to,join:userId=id"`
}

// ChatClear — особистий чат, який користувач видалив для себе. Повідомлення до ClearedAt йому не
// показуються; Hidden — чату немає в списку, поки хтось не напише або він не відкриє чат знову.
type ChatClear struct {
	bun.BaseModel `bun:"table:chat_clears,alias:cc"`

	ChatID    string `bun:"chatId,pk"`
	UserID    string `bun:"userId,pk"`
	ClearedAt Time   `bun:"clearedAt"`
	Hidden    bool   `bun:"hidden"`
}

type Message struct {
	bun.BaseModel `bun:"table:messages,alias:m"`

	ID        string `bun:"id,pk"`
	ChatID    string `bun:"chatId"`
	Seq       int64  `bun:"seq"` // номер у чаті: 1, 2, 3...
	SenderID  string `bun:"senderId"`
	Text      string `bun:"text"`
	IsSystem  bool   `bun:"isSystem"` // SenderID — користувач, якого стосується подія
	CreatedAt Time   `bun:"createdAt"`

	Sender *User `bun:"rel:belongs-to,join:senderId=id"`
}

type Contact struct {
	bun.BaseModel `bun:"table:contacts,alias:ct"`

	ID        string `bun:"id,pk"`
	OwnerID   string `bun:"ownerId"`
	ContactID string `bun:"contactId"`
	CreatedAt Time   `bun:"createdAt"`

	User *User `bun:"rel:belongs-to,join:contactId=id"`
}

// PublicUser обмежує запит полями, які можна показувати іншим: без email і хешу пароля.
func PublicUser(q *bun.SelectQuery) *bun.SelectQuery {
	return q.Column("id", "username", "displayName")
}
