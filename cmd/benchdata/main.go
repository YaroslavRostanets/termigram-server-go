// benchdata створює і видаляє тестові дані для termigram-client/benchmarks: те саме, що provision.js
// робить у контейнері сервера на NestJS. Вхід: BENCH_ARGS, JSON у base64. Вихід: один рядок JSON.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/uptrace/bun"
	"golang.org/x/crypto/bcrypt"

	"termigram-server/internal/config"
	"termigram-server/internal/db"
	"termigram-server/internal/session"
)

type args struct {
	Action    string `json:"action"`
	Run       string `json:"run"`
	Password  string `json:"password"`
	Clients   int    `json:"clients"`
	GroupSize int    `json:"groupSize"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	raw, err := base64.StdEncoding.DecodeString(os.Getenv("BENCH_ARGS"))
	if err != nil {
		return err
	}
	var a args
	if err := json.Unmarshal(raw, &a); err != nil {
		return err
	}
	if a.Run != "" && !regexp.MustCompile(`^[a-z0-9]+$`).MatchString(a.Run) {
		return errors.New("bad run id")
	}
	d, err := db.Open(config.LoadDB(os.Getenv))
	if err != nil {
		return err
	}
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var result any
	if a.Action == "create" {
		result, err = create(ctx, d, a)
	} else {
		result, err = cleanup(ctx, d, a.Run)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func create(ctx context.Context, d *bun.DB, a args) (any, error) {
	if a.Run == "" || a.Clients < 1 || a.Clients > 1000 || a.GroupSize < 1 {
		return nil, errors.New("bad arguments")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(a.Password), 10) // як у сервера
	if err != nil {
		return nil, err
	}
	type email struct {
		Email string `json:"email"`
	}
	var emails []email
	var groupIDs []string
	var users []db.User
	var groups []db.Chat
	var members []db.ChatMember
	now := db.Now()
	for i := range a.Clients {
		if i%a.GroupSize == 0 {
			id := uuid.NewString()
			groupIDs = append(groupIDs, id)
			groups = append(groups, db.Chat{ID: id, Title: fmt.Sprintf("bench_%s_g%d", a.Run, len(groups)), IsGroup: true, CreatedAt: now, UpdatedAt: now})
		}
		name := fmt.Sprintf("bench_%s_%d", a.Run, i)
		u := db.User{ID: uuid.NewString(), Username: name, Email: name + "@bench.invalid", PasswordHash: string(hash),
			DisplayName: name, DisplayNameNorm: name, IsVerified: true, CreatedAt: now, UpdatedAt: now}
		users, emails = append(users, u), append(emails, email{u.Email})
		members = append(members, db.ChatMember{ChatID: groupIDs[len(groupIDs)-1], UserID: u.ID})
	}
	err = d.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, rows := range []any{&users, &groups, &members} {
			if _, err := tx.NewInsert().Model(rows).Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	})
	return map[string]any{
		"users": emails, "groups": groupIDs,
		"server": map[string]string{"url": os.Getenv("MQTT_URL"), "username": os.Getenv("MQTT_USERNAME"),
			"password": os.Getenv("MQTT_PASSWORD"), "prefix": os.Getenv("MQTT_TOPIC_PREFIX")},
	}, err
}

// cleanup зачіпає лише акаунти з адресами @bench.invalid. `.invalid` — зарезервований домен,
// тож справжній підтверджений акаунт такої адреси мати не може.
func cleanup(ctx context.Context, d *bun.DB, run string) (any, error) {
	res := struct {
		Users          int `json:"users"`
		Groups         int `json:"groups"`
		Messages       int `json:"messages"`
		UniqueMessages int `json:"uniqueMessages"`
		Left           int `json:"left"`
	}{}
	like := `bench\_%`
	if run != "" {
		like = `bench\_` + run + `\_%`
	}
	benchUsers := func(d bun.IDB) *bun.SelectQuery {
		return d.NewSelect().Model((*db.User)(nil)).Column("id").Where(`username LIKE ? ESCAPE '\'`, like).Where("email LIKE '%@bench.invalid'")
	}
	var sessions []string
	err := d.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var users, chats []string
		if err := benchUsers(tx).Scan(ctx, &users); err != nil || len(users) == 0 {
			return err
		}
		res.Users = len(users)
		if err := tx.NewSelect().Model((*db.Session)(nil)).Column("id").Where(`"userId" IN (?)`, bun.List(users)).Scan(ctx, &sessions); err != nil {
			return err
		}
		if err := tx.NewSelect().Model((*db.Chat)(nil)).Column("id").Where(`title LIKE ? ESCAPE '\'`, like).
			Where(`id IN (SELECT "chatId" FROM chat_users WHERE "userId" IN (?))`, bun.List(users)).Scan(ctx, &chats); err != nil {
			return err
		}
		remove := func(model any, column string, ids []string) error {
			_, err := tx.NewDelete().Model(model).Where("? IN (?)", bun.Ident(column), bun.List(ids)).Exec(ctx)
			return err
		}
		if res.Groups = len(chats); len(chats) > 0 {
			if err := tx.NewSelect().Model((*db.Message)(nil)).ColumnExpr("COUNT(*), COUNT(DISTINCT text)").
				Where(`"chatId" IN (?)`, bun.List(chats)).Scan(ctx, &res.Messages, &res.UniqueMessages); err != nil {
				return err
			}
			if err := errors.Join(remove((*db.Message)(nil), "chatId", chats), remove((*db.ChatClear)(nil), "chatId", chats),
				remove((*db.ChatMember)(nil), "chatId", chats), remove((*db.Chat)(nil), "id", chats)); err != nil {
				return err
			}
		}
		return errors.Join(remove((*db.Session)(nil), "userId", users), remove((*db.User)(nil), "id", users))
	})
	if err != nil {
		return nil, err
	}
	left, err := benchUsers(d).Count(ctx)
	if err != nil {
		return nil, err
	}
	res.Left = int(left)

	// Сесії, що не вийшли самі (генератор зупинили)
	if url := os.Getenv("REDIS_URL"); url != "" && len(sessions) > 0 {
		opts, err := redis.ParseURL(url)
		if err != nil {
			return nil, err
		}
		client := redis.NewClient(opts)
		defer client.Close()
		if err := session.NewStore(client).Remove(ctx, sessions); err != nil {
			return nil, err
		}
	}
	return res, nil
}
