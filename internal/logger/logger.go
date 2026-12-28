// Package logger пише у stdout/stderr у тому ж форматі, що й сервер на NestJS.
// У лог не можна писати текст повідомлень, ключі, коди, паролі, email та імена користувачів.
package logger

import (
	"fmt"
	"os"
	"strings"
)

type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

var names = []string{"debug", "info", "warn", "error"}

var level = LevelInfo

func (l Level) String() string { return names[l] }

// SetLevel читає LOG_LEVEL; невідоме значення означає info. Викликати до запуску горутин.
func SetLevel(name string) {
	level = LevelInfo
	for i, n := range names {
		if n == strings.ToLower(strings.TrimSpace(name)) {
			level = Level(i)
		}
	}
}

func Current() Level { return level }

func Debug(format string, args ...any) {
	if level <= LevelDebug {
		fmt.Fprintf(os.Stdout, "DEBUG "+format+"\n", args...)
	}
}

func Info(format string, args ...any) {
	if level <= LevelInfo {
		fmt.Fprintf(os.Stdout, format+"\n", args...)
	}
}

func Warn(format string, args ...any) {
	if level <= LevelWarn {
		fmt.Fprintf(os.Stderr, "WARN "+format+"\n", args...)
	}
}

func Error(format string, args ...any) { fmt.Fprintf(os.Stderr, "ERROR "+format+"\n", args...) }

// ShortID — початок ID сесії. ID з топіка задає клієнт, тож прибираємо символи, що зіпсували б лог.
func ShortID(id string) string {
	if r := []rune(id); len(r) > 8 {
		id = string(r[:8])
	}
	return strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '?'
	}, id)
}
