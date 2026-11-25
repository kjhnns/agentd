package sqlstore_test

import (
	"testing"
	"time"

	"github.com/kjhnns/agentd/internal/fuel"
)

func TestPinnedOldPortionUsesNewestPortion(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name    string
		oldDays int
		scale   float64
		want    float64
	}{
		{"recent pin", 21, 1, 200},
		{"expired pin", 61, 1, 200},
		{"scaled pin", 61, 1.5, 300},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				oldPortion, newPortion, rank := 100.0, 200.0, 3
				uses := []fuel.ButtonUse{
					{Key: "old-portion", Item: "rice", Kind: "food", PortionG: &oldPortion, At: now.Add(-time.Duration(tt.oldDays) * 24 * time.Hour)},
					{Key: "new-portion", Item: "rice", Kind: "food", PortionG: &newPortion, At: now.Add(-time.Hour)},
					{Key: "unrelated", Item: "apple", Kind: "food", At: now},
				}
				if reverse {
					uses[0], uses[1] = uses[1], uses[0]
				}
				prefs := []fuel.ButtonPreference{{Key: "old-portion", PinRank: &rank, Scale: &tt.scale}}
				got := fuel.RankButtons(uses, prefs, now, 2)
				if len(got) != 2 {
					t.Fatalf("buttons=%+v", got)
				}
				b := got[0]
				if b.Key != "old-portion" || b.PinRank == nil || *b.PinRank != rank || b.PortionG == nil || *b.PortionG != tt.want || b.Item != "rice" || !b.LastUsedAt.Equal(now.Add(-time.Hour)) {
					t.Fatalf("pinned button=%+v, want newest portion %g", b, tt.want)
				}
			}
		})
	}
}
