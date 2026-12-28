package chat

import (
	"slices"
	"testing"

	"termigram-server/internal/db"
)

func member(id string, delivered, read int64) db.ChatMember {
	return db.ChatMember{UserID: id, LastDeliveredSeq: delivered, LastReadSeq: read}
}

func TestPlanMove(t *testing.T) {
	members := []db.ChatMember{member("me", 2, 1), member("sender", 5, 5), member("slow", 0, 0)}
	for _, tc := range []struct {
		name            string
		members         []db.ChatMember
		delivered, read int64
		want            *cursorMove
	}{
		{"back", members, 1, 1, nil},
		{"not a member", members[1:], 5, 5, nil},
		{"delivered only", members, 4, 0, &cursorMove{4, 1, false, []string{"sender"}}},
		{"read is delivered, clamped to the last", members, 0, toEnd, &cursorMove{5, 5, true, []string{"sender", "sender"}}},
		{"first of all", []db.ChatMember{member("me", 0, 0), member("x", 0, 0), member("y", 0, 0)}, 1, 0, &cursorMove{1, 0, false, []string{"x", "y"}}},
		{"others are ahead", []db.ChatMember{member("me", 0, 0), member("x", 5, 5), member("y", 5, 5)}, 3, 3, &cursorMove{3, 3, true, nil}},
	} {
		got := planMove(tc.members, "me", 5, tc.delivered, tc.read)
		if (got == nil) != (tc.want == nil) {
			t.Errorf("%s: %+v", tc.name, got)
		} else if got != nil && (got.delivered != tc.want.delivered || got.read != tc.want.read || got.readMoved != tc.want.readMoved || !slices.Equal(got.affected, tc.want.affected)) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
