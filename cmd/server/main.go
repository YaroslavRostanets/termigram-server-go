// Сервер Termigram. Без аргументів — запуск, `server migrate` — лише підготувати схему БД.
package main

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/joho/godotenv"

	"termigram-server/internal/app"
	"termigram-server/internal/config"
	"termigram-server/internal/db"
	"termigram-server/internal/logger"
)

func main() {
	if err := run(); err != nil {
		logger.Error("[SERVER] %v", err)
		os.Exit(1)
	}
}

func run() error {
	if err := godotenv.Load(); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf(".env cannot be read") // помилка godotenv може містити вміст файлу
	}
	logger.SetLevel(os.Getenv("LOG_LEVEL"))
	if len(os.Args) > 1 {
		if os.Args[1] != "migrate" {
			return fmt.Errorf("unknown command %q, usage: server [migrate]", os.Args[1])
		}
		return migrate()
	}

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	pick := func(ok bool, yes, no string) string {
		if ok {
			return yes
		}
		return no
	}
	logger.Info("[SERVER] Starting: %s, env %s, db %s, sessions in %s, workers %s, log level %s", runtime.Version(),
		pick(cfg.Production, "production", "development"), pick(cfg.DB.Postgres, "postgres", "sqlite"),
		pick(cfg.RedisURL != "", "redis", "memory"), pick(cfg.MQTT.SharedGroup != "", "shared", "single"), logger.Current())

	a := app.New(cfg)
	if err := a.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.StartTimeout())
	defer cancel()
	if err := a.Start(ctx); err != nil {
		return fmt.Errorf("failed to start: %w", err)
	}
	signal := <-a.Wait()
	logger.Info("[SERVER] Shutting down (%s)", signal.Signal)
	ctx, cancel = context.WithTimeout(context.Background(), a.StopTimeout())
	defer cancel()
	return a.Stop(ctx)
}

func migrate() error {
	d, err := db.Open(config.LoadDB(os.Getenv))
	if err != nil {
		return err
	}
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := db.Prepare(ctx, d, true); err != nil {
		return err
	}
	fmt.Println("[Migrate] Database schema is up to date")
	return nil
}
