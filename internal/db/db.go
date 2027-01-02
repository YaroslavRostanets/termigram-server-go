// Package db — PostgreSQL і SQLite через Bun. Схема та сама, що створює TypeORM у сервері
// на NestJS, тож обидва сервери працюють з однією базою.
package db

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	_ "modernc.org/sqlite"

	"termigram-server/internal/config"
)

//go:embed schema_postgres.sql
var postgresSchema string

//go:embed schema_sqlite.sql
var sqliteSchema string

func Open(cfg config.DB) (*bun.DB, error) {
	if cfg.Postgres {
		pc, err := pgx.ParseConfig("sslmode=disable")
		if err != nil {
			return nil, err
		}
		port, err := strconv.ParseUint(cfg.Port, 10, 16)
		if err != nil {
			return nil, errors.New("DB_PORT must be a port number")
		}
		pc.Host, pc.Port, pc.User, pc.Password, pc.Database = cfg.Host, uint16(port), cfg.Username, cfg.Password, cfg.Name
		pc.Fallbacks = nil
		// Bun сам підставляє параметри в запит, тож готувати кожен окремий текст запиту немає сенсу
		pc.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		pc.RuntimeParams["standard_conforming_strings"] = "on" // на це розраховує екранування рядків у Bun
		pc.RuntimeParams["client_encoding"] = "UTF8"
		pc.RuntimeParams["timezone"] = "UTC" // колонки timestamp без зони містять UTC
		pool := stdlib.OpenDB(*pc)
		pool.SetMaxOpenConns(10) // як у пулі node-postgres
		pool.SetMaxIdleConns(10)
		return bun.NewDB(pool, pgdialect.New()), nil
	}
	if err := os.MkdirAll(filepath.Dir(cfg.SQLitePath), 0o755); err != nil {
		return nil, err
	}
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(cfg.SQLitePath)+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// Одне з'єднання, як і в TypeORM: записи не блокують одне одного. Тому всередині RunInTx
	// можна використовувати лише tx.
	pool.SetMaxOpenConns(1)
	return bun.NewDB(pool, sqlitedialect.New()), nil
}

func IsPostgres(d bun.IDB) bool { return d.Dialect().Name() == dialect.PG }

// Affected повертає кількість змінених рядків.
func Affected(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func IsUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "23505"
	}
	return err != nil && strings.Contains(err.Error(), "UNIQUE")
}

const (
	defaultPageSize = 50
	maxPageSize     = 100
)

// Page нормалізує limit/offset від клієнта: 0 означає розмір за замовчуванням.
func Page(limit, offset int32) (int64, int64) {
	if limit == 0 {
		limit = defaultPageSize
	}
	return int64(min(max(limit, 1), maxPageSize)), int64(max(offset, 0))
}

// SplitPage: запит робиться на limit+1 рядків, і зайвий означає, що є наступна сторінка.
func SplitPage[T any](rows []T, limit int64) ([]T, bool) {
	if int64(len(rows)) > limit {
		return rows[:limit], true
	}
	return rows, false
}

// Prepare створює схему в порожній базі (якщо migrate) і перевіряє, що наявна схема актуальна.
// Старі бази оновлює лише сервер на NestJS: його міграції тут не повторено.
func Prepare(ctx context.Context, d *bun.DB, migrate bool) error {
	exists := `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'users'`
	schema := sqliteSchema
	if IsPostgres(d) {
		exists = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'users'`
		schema = postgresSchema
	}
	var found int
	if err := d.NewRaw(exists).Scan(ctx, &found); err != nil {
		return err
	}
	if found == 0 {
		if !migrate {
			return errors.New("the database is empty: run the migrate command first")
		}
		err := d.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			for _, statement := range strings.Split(schema, ";\n") {
				if strings.TrimSpace(statement) == "" {
					continue
				}
				if _, err := tx.ExecContext(ctx, statement); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("create the schema: %w", err)
		}
	}
	for _, model := range []any{(*User)(nil), (*Session)(nil), (*RefreshToken)(nil), (*ServerIdentity)(nil), (*Chat)(nil),
		(*ChatMember)(nil), (*ChatClear)(nil), (*Message)(nil), (*Contact)(nil)} {
		if _, err := d.NewSelect().Model(model).Where("1 = 0").Exec(ctx); err != nil {
			return fmt.Errorf("the database schema is outdated, update it with termigram-server (node dist/migrate): %w", err)
		}
	}
	return nil
}
