package accounts

import (
	"context"
	"testing"
	"time"
)

func TestTelegramGoalsMode(t *testing.T) {
	for _, change := range []string{"restart", "done", "unlink", "same account", "other account", "disable", "delete", "save", "stale"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			l := testLifecycle(t, s, time.Second)
			a := testAccount(t, s)
			b := testAccount(t, s)
			code := testCode(t, s, a.ID, PurposeTelegram)
			if result, err := l.ExecuteTelegramCommand(ctx, 1, 123, "start", code, "", ""); err != nil || result != "linked" {
				t.Fatal(result, err)
			}
			id, v, err := l.LinkVersion(ctx, 123)
			if err != nil {
				t.Fatal(err)
			}
			if result, err := l.ExecuteTelegramCommand(ctx, 2, 123, "goals", "", id, v); err != nil || result != "goals" {
				t.Fatal(result, err)
			}
			if active, err := l.TelegramGoalsMode(ctx, 123, id, v); err != nil || !active {
				t.Fatal(active, err)
			}
			switch change {
			case "restart":
				if err := l.owner.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := Open(s.path)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				s = reopened
				l = testLifecycle(t, s, time.Second)
			case "done":
				if result, err := l.ExecuteTelegramCommand(ctx, 3, 123, "done", "", id, v); err != nil || result != "done" {
					t.Fatal(result, err)
				}
				// Replaying /goals cannot undo a later /done.
				if result, err := l.ExecuteTelegramCommand(ctx, 2, 123, "goals", "", id, v); err != nil || result != "goals" {
					t.Fatal(result, err)
				}
			case "unlink":
				if err := s.UnlinkTelegram(ctx, id, 123); err != nil {
					t.Fatal(err)
				}
			case "same account", "other account":
				target := a.ID
				if change == "other account" {
					target = b.ID
				}
				code := testCode(t, s, target, PurposeTelegram)
				if _, err := s.RedeemTelegramCode(ctx, code, 123); err != nil {
					t.Fatal(err)
				}
			case "disable":
				if err := l.Disable(ctx, id); err != nil {
					t.Fatal(err)
				}
			case "delete":
				if _, err := l.Delete(ctx, id); err != nil {
					t.Fatal(err)
				}
				if err := l.Cleanup(ctx, id, func(context.Context) error { return nil }); err != nil {
					t.Fatal(err)
				}
				scanPrivateValues(t, s, "123")
			case "save":
				lease, err := l.BeginTelegram(ctx, 123, id, v, 1)
				if err != nil {
					t.Fatal(err)
				}
				err = lease.Commit(func(ctx context.Context) error { return l.FinishTelegramGoals(ctx, 123, id, v) })
				lease.Done()
				if err != nil {
					t.Fatal(err)
				}
			case "stale":
				if result, err := l.ExecuteTelegramCommand(ctx, 3, 123, "done", "", id, "wrong"); err != nil || result != "stale" {
					t.Fatal(result, err)
				}
			}
			active, err := l.TelegramGoalsMode(ctx, 123, id, v)
			want := change == "restart" || change == "stale"
			if active != want {
				t.Fatalf("active=%v want=%v error=%v", active, want, err)
			}
			if change == "same account" || change == "other account" {
				id, v, err := l.LinkVersion(ctx, 123)
				if err != nil {
					t.Fatal(err)
				}
				if active, err := l.TelegramGoalsMode(ctx, 123, id, v); err != nil || active {
					t.Fatal("mode followed replacement link", active, err)
				}
			}
		})
	}
}
