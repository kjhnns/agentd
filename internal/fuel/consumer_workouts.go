package fuel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

type consumerWorkoutInput struct {
	ClientID string   `json:"client_id"`
	Date     string   `json:"date"`
	Label    *string  `json:"label"`
	Kcal     *float64 `json:"kcal"`
	Minutes  *int     `json:"minutes"`
	ButtonID *string  `json:"button_id"`
	Source   string   `json:"source"`
	SourceID *string  `json:"source_id"`
}

type consumerWorkoutView struct {
	ID        string     `json:"id"`
	Date      string     `json:"date"`
	Label     string     `json:"label"`
	Kcal      float64    `json:"kcal"`
	Minutes   int        `json:"minutes"`
	Source    string     `json:"source"`
	SourceID  *string    `json:"source_id"`
	ButtonID  *string    `json:"button_id"`
	CreatedAt time.Time  `json:"created_at"`
	DeletedAt *time.Time `json:"deleted_at"`
}

func consumerWorkout(w sqlstore.Workout) consumerWorkoutView {
	return consumerWorkoutView{w.ID, w.RecordDate, w.Label, w.Kcal, w.Minutes, w.Source, w.SourceID, w.ButtonID, w.CreatedAt, w.DeletedAt}
}

type consumerWeightView struct {
	ID        string     `json:"id"`
	Date      string     `json:"date"`
	Kg        float64    `json:"kg"`
	Source    string     `json:"source"`
	SourceID  *string    `json:"source_id"`
	CreatedAt time.Time  `json:"created_at"`
	DeletedAt *time.Time `json:"deleted_at"`
}

func consumerWeight(w sqlstore.Weight) consumerWeightView {
	return consumerWeightView{w.ID, w.RecordDate, w.Kg, w.Source, w.SourceID, w.CreatedAt, w.DeletedAt}
}

// consumerReplay freezes successful client retries independently of source upserts.
func consumerReplay(ctx context.Context, db consumerMetaReader, id string, input any) (string, json.RawMessage, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	stored, err := db.LocalMeta(ctx, "consumer.receipt/"+id)
	if err != nil || stored == "" {
		return hash, nil, err
	}
	var receipt struct {
		Hash     string
		Response json.RawMessage
	}
	if err := json.Unmarshal([]byte(stored), &receipt); err != nil {
		return "", nil, err
	}
	if receipt.Hash != hash {
		return "", nil, errf(409, "client_id_conflict", false, "client_id was used for a different request")
	}
	return hash, receipt.Response, nil
}

func consumerRemember(ctx context.Context, db interface {
	SetLocalMeta(context.Context, string, string) error
}, id, hash string, response any) (any, error) {
	raw, err := json.Marshal(struct {
		Hash     string
		Response any
	}{hash, response})
	if err != nil {
		return nil, err
	}
	if err := db.SetLocalMeta(ctx, "consumer.receipt/"+id, string(raw)); err != nil {
		return nil, err
	}
	return response, nil
}

func consumerEntryID(prefix, clientID string) (string, error) {
	if strings.TrimSpace(clientID) == "" {
		return "", consumerInvalid("client_id", "required")
	}
	sum := sha256.Sum256([]byte(clientID))
	return prefix + hex.EncodeToString(sum[:]), nil
}
func consumerDate(date string) error {
	parsed, err := time.Parse("2006-01-02", date)
	if err != nil || parsed.Format("2006-01-02") != date {
		return consumerInvalid("date", "expected a calendar date as YYYY-MM-DD")
	}
	return nil
}
func consumerSource(source *string, sourceID *string) error {
	if *source == "" {
		*source = "api"
	}
	if *source != "api" && *source != "button" && *source != "import" {
		return consumerInvalid("source", "expected api, button or import")
	}
	if sourceID != nil && strings.TrimSpace(*sourceID) == "" {
		return consumerInvalid("source_id", "must not be empty")
	}
	return nil
}
func consumerWorkoutValues(label *string, kcal *float64, minutes *int) error {
	if label == nil || strings.TrimSpace(*label) == "" {
		return consumerInvalid("label", "required")
	}
	if kcal == nil || *kcal < 0 {
		return consumerInvalid("kcal", "required and nonnegative")
	}
	if minutes == nil || *minutes < 0 {
		return consumerInvalid("minutes", "required and nonnegative")
	}
	return nil
}

func (s *Service) consumerPostWorkout(r *http.Request, db *sqlstore.Store, raw []byte) (any, error) {
	var in consumerWorkoutInput
	if err := consumerDecode(raw, &in); err != nil {
		return nil, err
	}
	id, err := consumerEntryID("cw_", in.ClientID)
	if err != nil {
		return nil, err
	}
	var result any
	err = db.ConsumerTransact(r.Context(), func(tx *sqlstore.ConsumerTransaction) error {
		hash, replay, err := consumerReplay(r.Context(), tx, id, in)
		if err != nil {
			return err
		}
		if replay != nil {
			result = replay
			return nil
		}
		if in.Date == "" {
			in.Date, err = s.consumerToday(r.Context(), tx)
			if err != nil {
				return err
			}
		}
		if err := consumerDate(in.Date); err != nil {
			return err
		}
		if in.ButtonID != nil {
			buttons, err := tx.ListWorkoutButtons(r.Context())
			if err != nil {
				return err
			}
			found := false
			for _, b := range buttons {
				if b.ID != *in.ButtonID {
					continue
				}
				found = true
				if in.Label == nil {
					in.Label = &b.Label
				}
				if in.Kcal == nil {
					in.Kcal = &b.Kcal
				}
				if in.Minutes == nil {
					in.Minutes = &b.Minutes
				}
				break
			}
			if !found {
				return errf(404, "not_found", false, "no such workout button")
			}
			if in.Source == "" {
				in.Source = "button"
			}
		}
		if err := consumerSource(&in.Source, in.SourceID); err != nil {
			return err
		}
		if err := consumerWorkoutValues(in.Label, in.Kcal, in.Minutes); err != nil {
			return err
		}
		out, err := tx.UpsertWorkout(r.Context(), sqlstore.Workout{ID: id, RecordDate: in.Date, Label: *in.Label, Kcal: *in.Kcal, Minutes: *in.Minutes, Source: in.Source, SourceID: in.SourceID, ButtonID: in.ButtonID, CreatedAt: s.o.Now()})
		if err != nil {
			return err
		}
		result, err = consumerRemember(r.Context(), tx, id, hash, consumerWorkout(out))
		return err
	})
	return result, err
}

func (s *Service) consumerGetWorkouts(r *http.Request, db *sqlstore.Store, _ []byte) (any, error) {
	date := r.URL.Query().Get("date")
	var err error
	if date == "" {
		date, err = s.consumerToday(r.Context(), db)
		if err != nil {
			return nil, err
		}
	}
	if err := consumerDate(date); err != nil {
		return nil, err
	}
	rows, err := db.ListWorkouts(r.Context(), date, date)
	if err != nil {
		return nil, err
	}
	out := []consumerWorkoutView{}
	for _, row := range rows {
		out = append(out, consumerWorkout(row))
	}
	return map[string]any{"workouts": out}, nil
}
func (s *Service) consumerDeleteWorkout(r *http.Request, db *sqlstore.Store, _ []byte) (any, error) {
	err := db.DeleteWorkout(r.Context(), r.PathValue("id"), s.o.Now())
	return map[string]any{"deleted": true}, err
}

func (s *Service) consumerPostWeight(r *http.Request, db *sqlstore.Store, raw []byte) (any, error) {
	var in struct {
		ClientID string   `json:"client_id"`
		Date     string   `json:"date"`
		Kg       *float64 `json:"kg"`
		Source   string   `json:"source"`
		SourceID *string  `json:"source_id"`
	}
	if err := consumerDecode(raw, &in); err != nil {
		return nil, err
	}
	id, err := consumerEntryID("cwt_", in.ClientID)
	if err != nil {
		return nil, err
	}
	var result any
	err = db.ConsumerTransact(r.Context(), func(tx *sqlstore.ConsumerTransaction) error {
		hash, replay, err := consumerReplay(r.Context(), tx, id, in)
		if err != nil {
			return err
		}
		if replay != nil {
			result = replay
			return nil
		}
		if in.Kg == nil || *in.Kg < 20 || *in.Kg > 400 {
			return consumerInvalid("kg", "required and between 20 and 400")
		}
		if in.Date == "" {
			in.Date, err = s.consumerToday(r.Context(), tx)
			if err != nil {
				return err
			}
		}
		if err := consumerDate(in.Date); err != nil {
			return err
		}
		if err := consumerSource(&in.Source, in.SourceID); err != nil {
			return err
		}
		out, err := tx.UpsertWeight(r.Context(), sqlstore.Weight{ID: id, RecordDate: in.Date, Kg: *in.Kg, Source: in.Source, SourceID: in.SourceID, CreatedAt: s.o.Now()})
		if err != nil {
			return err
		}
		if *in.Kg >= 30 && *in.Kg <= 300 {
			safety, err := protocolEnsureGoalSafety(r.Context(), tx)
			if err != nil {
				return err
			}
			if completeSafetyFacts(safety.Facts) {
				safety.Facts.WeightKG = in.Kg
				if err := protocolWriteGoalSafety(r.Context(), tx, safety); err != nil {
					return err
				}
			}
		}
		result, err = consumerRemember(r.Context(), tx, id, hash, consumerWeight(out))
		return err
	})
	return result, err
}
func (s *Service) consumerGetWeights(r *http.Request, db *sqlstore.Store, _ []byte) (any, error) {
	days, err := consumerLimit(r, "days", 30, 400)
	if err != nil {
		return nil, err
	}
	today, err := s.consumerToday(r.Context(), db)
	if err != nil {
		return nil, err
	}
	rows, err := db.ListWeights(r.Context(), dateAdd(today, 1-days), today)
	if err != nil {
		return nil, err
	}
	out := []consumerWeightView{}
	for _, row := range rows {
		out = append(out, consumerWeight(row))
	}
	return map[string]any{"weights": out}, nil
}
func (s *Service) consumerDeleteWeight(r *http.Request, db *sqlstore.Store, _ []byte) (any, error) {
	err := db.DeleteWeight(r.Context(), r.PathValue("id"), s.o.Now())
	return map[string]any{"deleted": true}, err
}
