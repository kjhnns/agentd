package accounts

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfirmationAdmissionClaim(t *testing.T) {
	s := testStore(t)
	a := testAccount(t, s)
	ctx := context.Background()
	day := "2026-11-27"
	limits := Limits{Turns: 1}
	if result, err := s.AdmitWithQuota(ctx, a.ID, "question", "hash", false, limits, day); err != nil || result != New {
		t.Fatal(result, err)
	}
	// The pending action remains live until its domain transaction finishes.
	validate := func(context.Context) (string, error) { return "question", nil }
	var wg sync.WaitGroup
	var admitted atomic.Int32
	var winner string
	var mu sync.Mutex
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			client := fmt.Sprintf("accept-%d", i)
			result, err := s.AdmitConfirmation(ctx, a.ID, client, "hash", false, limits, day, validate)
			if err != nil {
				t.Error(err)
				return
			}
			if result == New {
				admitted.Add(1)
				mu.Lock()
				winner = client
				mu.Unlock()
			} else if result != OverQuota {
				t.Errorf("admission=%s", result)
			}
		}(i)
	}
	wg.Wait()
	if admitted.Load() != 1 || countSQL(t, s, "SELECT count(*) FROM admissions") != 2 || countSQL(t, s, "SELECT count(*) FROM confirmation_admissions") != 1 || countSQL(t, s, "SELECT sum(turns) FROM usage") != 1 {
		t.Fatal("confirmation did not claim exactly one reservation")
	}
	// A restart keeps the claim even if execution did not consume the question.
	path := s.path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if result, err := s.AdmitConfirmation(ctx, a.ID, "after-restart", "hash", false, limits, day, validate); err != nil || result != OverQuota {
		t.Fatal(result, err)
	}
	neverValidate := func(context.Context) (string, error) {
		t.Error("replay revalidated the pending action")
		return "", nil
	}
	if result, err := s.AdmitConfirmation(ctx, a.ID, winner, "hash", false, limits, day, neverValidate); err != nil || result != Replay {
		t.Fatal(result, err)
	}
	if result, err := s.AdmitConfirmation(ctx, a.ID, winner, "changed", false, limits, day, neverValidate); err != nil || result != Conflict {
		t.Fatal(result, err)
	}
}

func TestConfirmationAdmissionOrdinaryQuota(t *testing.T) {
	for _, parent := range []string{"", "unknown", "foreign"} {
		t.Run(parent, func(t *testing.T) {
			s := testStore(t)
			a, other := testAccount(t, s), testAccount(t, s)
			ctx := context.Background()
			day := "2026-11-27"
			if result, err := s.AdmitWithQuota(ctx, other.ID, "foreign", "hash", false, Limits{}, day); err != nil || result != New {
				t.Fatal(result, err)
			}
			validate := func(context.Context) (string, error) { return parent, nil }
			for i := 0; i < 4; i++ {
				want := OverQuota
				if i == 0 {
					want = New
				}
				if result, err := s.AdmitConfirmation(ctx, a.ID, fmt.Sprint(i), "hash", false, Limits{Turns: 1}, day, validate); err != nil || result != want {
					t.Fatal(result, err)
				}
			}
			if countSQL(t, s, "SELECT count(*) FROM admissions WHERE account_id = ?", a.ID) != 1 || countSQL(t, s, "SELECT count(*) FROM confirmation_admissions") != 0 {
				t.Fatal("ordinary admission added a claim or exceeded quota")
			}
		})
	}
}

func TestConfirmationClaimRollbackCleanup(t *testing.T) {
	for _, missing := range []string{"admission", "account", "deleted account"} {
		t.Run(missing, func(t *testing.T) {
			s := testStore(t)
			a := testAccount(t, s)
			ctx := context.Background()
			const secret = "orphan-confirmation-private-client-379521"
			// Recreate the previous claim schema and its completed deletion.
			execSQL(t, s, `DROP TABLE confirmation_admissions;
 CREATE TABLE confirmation_admissions(account_id TEXT NOT NULL REFERENCES accounts(id), parent_client_id TEXT NOT NULL, client_id TEXT NOT NULL, PRIMARY KEY(account_id,parent_client_id));`)
			execSQL(t, s, "INSERT INTO admissions VALUES (?, 'parent', 'hash', '2026-11-27', '')", a.ID)
			execSQL(t, s, "INSERT INTO confirmation_admissions VALUES (?, 'parent', ?)", a.ID, secret)
			execSQL(t, s, lifecycleSchema)
			execSQL(t, s, "UPDATE accounts SET status='deleted' WHERE id=?", a.ID)
			execSQL(t, s, "UPDATE account_lifecycle SET cleanup_pending=0 WHERE account_id=?", a.ID)
			if missing == "admission" {
				execSQL(t, s, "DELETE FROM admissions WHERE account_id=?", a.ID)
			} else if missing == "account" {
				execSQL(t, s, "PRAGMA foreign_keys=OFF")
				execSQL(t, s, "DELETE FROM accounts WHERE id=?", a.ID)
				execSQL(t, s, "PRAGMA foreign_keys=ON")
			}
			// Keep the old handle open so closing it cannot scrub the WAL for us.
			next, err := Open(s.path)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			owner, err := AcquireOwner(filepath.Dir(s.path))
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			pinned, err := s.read.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer pinned.Rollback()
			var count int
			if err = pinned.QueryRow("SELECT count(*) FROM confirmation_admissions").Scan(&count); err != nil || count != 1 {
				t.Fatal(count, err)
			}
			if _, err = NewLifecycle(ctx, next, owner, time.Second); err == nil {
				t.Fatal("startup ignored the pinned WAL")
			}
			if err = pinned.Rollback(); err != nil {
				t.Fatal(err)
			}
			if _, err = NewLifecycle(ctx, next, owner, time.Second); err != nil {
				t.Fatal(err)
			}
			if countSQL(t, next, "SELECT count(*) FROM confirmation_admissions") != 0 {
				t.Fatal("orphan claim survived startup")
			}
			scanRawPrivateValues(t, next.path, []byte(secret))
			// The upgraded schema also protects deletion by a rolled-back binary.
			active := testAccount(t, next)
			execSQL(t, next, "INSERT INTO admissions VALUES (?, 'parent', 'hash', '2026-11-27', '')", active.ID)
			execSQL(t, next, "INSERT INTO confirmation_admissions VALUES (?, 'parent', ?)", active.ID, secret)
			execSQL(t, next, "DELETE FROM admissions WHERE account_id=?", active.ID)
			if countSQL(t, next, "SELECT count(*) FROM confirmation_admissions") != 0 {
				t.Fatal("parent deletion did not cascade")
			}
			if err = truncateWAL(ctx, next.db); err != nil {
				t.Fatal(err)
			}
			scanRawPrivateValues(t, next.path, []byte(secret))
		})
	}
}
