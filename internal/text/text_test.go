package text

import (
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{" АЛІСА ": "аліса", "И\u0306": "й", "ΣΑΣ": "σας", "\ufeffX\u00a0": "x"} {
		if got := NormalizeDisplayName(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if got := NormalizeUsername(" @Bob "); got != "bob" {
		t.Error(got)
	}
	if got := EscapeLike(`a%_\`); got != `a\%\_\\` {
		t.Error(got)
	}
}

func TestValidate(t *testing.T) {
	if ValidateMessage(strings.Repeat("👋", 4096)) != "" || ValidateMessage(strings.Repeat("a", 4097)) == "" || ValidateMessage(" \n") == "" {
		t.Error("message length must be counted in characters")
	}
	for _, name := range []string{"", "#x", "a\nb", "a\u2028b", strings.Repeat("я", 51)} {
		if ValidateDisplayName(name) == "" {
			t.Errorf("%q accepted", name)
		}
	}
	for email, ok := range map[string]bool{"a@b.co": true, "a@b": false, "a b@c.d": false, "<a@b.co>": false, "a@b@c.d": false} {
		if ValidEmail(email) != ok {
			t.Error(email)
		}
	}
	if CutUTF16("ab👋", 3) != "ab" || CutUTF16("ab👋", 4) != "ab👋" {
		t.Error("CutUTF16")
	}
}
