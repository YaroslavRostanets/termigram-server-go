// Package text — правила для імен, username, email і повідомлень. Мають давати ті самі
// результати, що й JavaScript-код сервера на NestJS: обидва працюють з однією БД.
package text

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

const (
	MaxMessageLength = 4096
	maxDisplayName   = 50
)

var (
	usernameRE = regexp.MustCompile(`^[a-z0-9_]{3,24}$`)
	emailRE    = regexp.MustCompile(`^[^\s\v\p{Z}\x{FEFF}@<>()",;:]+@[^\s\v\p{Z}\x{FEFF}@<>()",;:]+\.[^\s\v\p{Z}\x{FEFF}@<>()",;:]+$`)
	likeEscape = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
)

// Trim — String.prototype.trim: на відміну від strings.TrimSpace, прибирає BOM і лишає U+0085.
func Trim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r == 0xFEFF || r != 0x85 && unicode.IsSpace(r) })
}

// lower — String.prototype.toLowerCase, зокрема кінцева сигма та İ. Caser має стан, тож щоразу новий.
func lower(s string) string {
	return cases.Lower(language.Und, cases.HandleFinalSigma(true)).String(s)
}

// UTF16Len — String.length у JavaScript.
func UTF16Len(s string) int { return len(utf16.Encode([]rune(s))) }

func NormalizeEmail(s string) string       { return lower(Trim(s)) }
func NormalizeDisplayName(s string) string { return lower(norm.NFC.String(Trim(s))) }
func NormalizeUsername(s string) string    { return lower(strings.TrimPrefix(Trim(s), "@")) }

// EscapeLike екранує LIKE-спецсимволи (разом з ESCAPE '\').
func EscapeLike(s string) string { return likeEscape.Replace(s) }

func ValidEmail(s string) bool { return UTF16Len(s) <= 254 && emailRE.MatchString(s) }

// Validate* повертають текст помилки або "".

func ValidateUsername(s string) string {
	if usernameRE.MatchString(s) {
		return ""
	}
	return "Username must be 3-24 characters: letters a-z, digits and _"
}

func ValidateDisplayName(s string) string {
	switch n := utf8.RuneCountInString(s); {
	case n == 0:
		return "Display name is required"
	case n > maxDisplayName:
		return fmt.Sprintf("Display name is too long (max %d characters)", maxDisplayName)
	case strings.HasPrefix(s, "#"):
		return "Display name cannot start with '#'"
	case strings.ContainsFunc(s, func(r rune) bool { return unicode.In(r, unicode.Cc, unicode.Zl, unicode.Zp) }):
		return "Display name contains invalid characters"
	}
	return ""
}

func ValidateMessage(s string) string {
	if Trim(s) == "" {
		return "Message is empty"
	}
	if utf8.RuneCountInString(s) > MaxMessageLength {
		return fmt.Sprintf("Message is too long (max %d characters)", MaxMessageLength)
	}
	return ""
}

// CutUTF16 — s.slice(0, max) у JavaScript, але без розрізаного навпіл символу в кінці.
func CutUTF16(s string, max int) string {
	n := 0
	for i, r := range s {
		if n += len(utf16.AppendRune(nil, r)); n > max {
			return s[:i]
		}
	}
	return s
}
