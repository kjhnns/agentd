package sqlstore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestConsumerTransactionRollback(t *testing.T) {
	for _, phase := range []string{"callback failure", "cancelled", "success"} {
		t.Run(phase, func(t *testing.T) {
			s, path := turnStore(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			failure := errors.New("injected failure")
			err := s.ConsumerTransact(ctx, func(tx *ConsumerTransaction) error {
				if _, err := tx.UpsertWeight(ctx, Weight{ID: "x", RecordDate: "2026-11-25", Kg: 80, Source: "api", CreatedAt: testTime}); err != nil {
					return err
				}
				if _, err := tx.RegisterMetric(ctx, MetricDefinition{ID: "x_a", Unit: "g", Describe: "A", FirstSeen: testTime}); err != nil {
					return err
				}
				if err := tx.SetLocalMeta(ctx, "consumer.receipt/x", `{"Hash":"hash","Response":{"date":"2026-11-25","kg":80}}`); err != nil {
					return err
				}
				if phase == "callback failure" {
					return failure
				}
				if phase == "cancelled" {
					cancel()
				}
				return nil
			})
			if phase == "callback failure" && !errors.Is(err, failure) {
				t.Fatalf("callback error: %v", err)
			}
			if phase == "cancelled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel error: %v", err)
			}
			if phase == "success" && err != nil {
				t.Fatal(err)
			}
			s = reopenTurnStore(t, s, path)
			weights, err := s.ListWeights(context.Background(), "2026-11-25", "2026-11-25")
			if err != nil {
				t.Fatal(err)
			}
			metrics, err := s.ListMetricDefinitions(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := s.LocalMeta(context.Background(), "consumer.receipt/x")
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if phase == "success" {
				want = 1
			}
			if len(weights) != want || len(metrics) != want || (receipt != "") != (want == 1) {
				t.Fatalf("partial transaction: weights=%+v metrics=%+v receipt=%s", weights, metrics, receipt)
			}
		})
	}
}

func TestConsumerTransactionGate(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fuel.sqlite")
			s, err := Open(path, WithConsumerSchema())
			if err != nil {
				t.Fatal(err)
			}
			if !enabled {
				s.Close()
				s, err = Open(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			defer s.Close()
			called := false
			err = s.ConsumerTransact(context.Background(), func(*ConsumerTransaction) error { called = true; return nil })
			if called != enabled || errors.Is(err, ErrConsumerSchema) == enabled {
				t.Fatalf("gate: called=%v error=%v", called, err)
			}
		})
	}
}

// The child exits with a live transaction to model a crash before receipt storage.
func TestConsumerTransactionProcessCrash(t *testing.T) {
	if path := os.Getenv("FUEL_CONSUMER_CRASH_DB"); path != "" {
		s, err := Open(path, WithConsumerSchema())
		if err != nil {
			t.Fatal(err)
		}
		err = s.ConsumerTransact(context.Background(), func(tx *ConsumerTransaction) error {
			ctx := context.Background()
			if os.Getenv("FUEL_CONSUMER_CRASH_KIND") == "weights" {
				_, err = tx.UpsertWeight(ctx, Weight{ID: "X", RecordDate: "2026-11-25", Kg: 80, Source: "api", CreatedAt: testTime})
			} else {
				_, err = tx.UpsertWorkout(ctx, Workout{ID: "X", RecordDate: "2026-11-25", Label: "Run", Kcal: 80, Minutes: 30, Source: "api", CreatedAt: testTime})
			}
			if err != nil {
				return err
			}
			os.Exit(0)
			return nil
		})
		t.Fatalf("crash point not reached: %v", err)
	}
	for _, kind := range []string{"weights", "workouts"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fuel.sqlite")
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(binary, "-test.run=^TestConsumerTransactionProcessCrash$")
			cmd.Env = append(os.Environ(), "FUEL_CONSUMER_CRASH_DB="+path, "FUEL_CONSUMER_CRASH_KIND="+kind)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("crash child: %v: %s", err, out)
			}
			s, err := Open(path, WithConsumerSchema())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var count int
			if err := s.db.QueryRow(`SELECT count(*) FROM ` + kind).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				t.Fatalf("row committed without receipt: %d", count)
			}
			// A retry after midnight is a fresh write because the crash committed nothing.
			ctx := context.Background()
			err = s.ConsumerTransact(ctx, func(tx *ConsumerTransaction) error {
				receipt, err := tx.LocalMeta(ctx, "consumer.receipt/X")
				if err != nil {
					return err
				}
				if receipt != "" {
					return errors.New("receipt survived rolled back write")
				}
				if kind == "weights" {
					_, err = tx.UpsertWeight(ctx, Weight{ID: "X", RecordDate: "2026-11-26", Kg: 80, Source: "api", CreatedAt: testTime})
				} else {
					_, err = tx.UpsertWorkout(ctx, Workout{ID: "X", RecordDate: "2026-11-26", Label: "Run", Kcal: 80, Minutes: 30, Source: "api", CreatedAt: testTime})
				}
				if err != nil {
					return err
				}
				return tx.SetLocalMeta(ctx, "consumer.receipt/X", `{"Hash":"hash","Response":{"date":"2026-11-26"}}`)
			})
			if err != nil {
				t.Fatal(err)
			}
			var date string
			if err := s.db.QueryRow(`SELECT record_date FROM ` + kind).Scan(&date); err != nil {
				t.Fatal(err)
			}
			if date != "2026-11-26" {
				t.Fatalf("retry date: %s", date)
			}
		})
	}
}
