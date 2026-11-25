package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

// consumerWrite is the shared boundary for consumer commits.
// Account dispatch holds the lifecycle lease before this boundary takes domain locks.
func (s *Service) consumerWrite(ctx context.Context, fn func() error) error {
	err := s.commitStore(ctx, func(context.Context) error { return fn() })
	if errors.Is(err, accounts.ErrUnauthorized) {
		return errf(401, "unauthorized", false, "missing or wrong token")
	}
	return err
}

type consumerIssues []goals.Issue

func (e consumerIssues) Error() string { return "invalid consumer input" }
func consumerInvalid(path, message string) error {
	return consumerIssues{{Path: path, Code: "invalid", Message: message}}
}

type consumerHandler func(*http.Request, *sqlstore.Store, []byte) (any, error)

// registerConsumerRoutes adds C7 routes only for an enabled Service.
func (s *Service) registerConsumerRoutes(mux *http.ServeMux) {
	if !s.o.Consumer {
		return
	}
	mux.HandleFunc("GET /fuel/goals", s.consumerRoute(s.consumerGetGoals))
	mux.HandleFunc("PUT /fuel/goals", s.consumerGoalsRoute)
	mux.HandleFunc("DELETE /fuel/goals", s.consumerRoute(s.consumerDeleteGoals))
	mux.HandleFunc("GET /fuel/buttons", s.consumerRoute(s.consumerGetButtons))
	mux.HandleFunc("POST /fuel/buttons/{key}/log", s.handleButtonLog)
	mux.HandleFunc("PUT /fuel/buttons/{key}", s.consumerRoute(s.consumerPutButton))
	mux.HandleFunc("POST /fuel/workout-buttons", s.consumerRoute(s.consumerPostWorkoutButton))
	mux.HandleFunc("DELETE /fuel/workout-buttons/{id}", s.consumerRoute(s.consumerDeleteWorkoutButton))
	mux.HandleFunc("POST /fuel/workouts", s.consumerRoute(s.consumerPostWorkout))
	mux.HandleFunc("GET /fuel/workouts", s.consumerRoute(s.consumerGetWorkouts))
	mux.HandleFunc("DELETE /fuel/workouts/{id}", s.consumerRoute(s.consumerDeleteWorkout))
	mux.HandleFunc("POST /fuel/weights", s.consumerRoute(s.consumerPostWeight))
	mux.HandleFunc("GET /fuel/weights", s.consumerRoute(s.consumerGetWeights))
	mux.HandleFunc("DELETE /fuel/weights/{id}", s.consumerRoute(s.consumerDeleteWeight))
	// The undo of a chat turn (contract C9). Registered here, not in the pinned legacy route table.
	mux.HandleFunc("POST /fuel/turn/{turn_id}/revert", s.handleProtocolRevert)
}

type consumerArrivalKey struct{}

// consumerWithArrival records when an account request reached the server.
func consumerWithArrival(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, consumerArrivalKey{}, at)
}

// consumerArrival returns the recorded arrival instant, or the fallback.
func consumerArrival(ctx context.Context, fallback time.Time) time.Time {
	if at, ok := ctx.Value(consumerArrivalKey{}).(time.Time); ok {
		return at
	}
	return fallback
}

// consumerGoalsRoute decides a PUT on its arrival instant: the one the account
// entry recorded before any wait, else the instant before the body read and
// the route lock.
func (s *Service) consumerGoalsRoute(w http.ResponseWriter, r *http.Request) {
	at := consumerArrival(r.Context(), s.o.Now())
	handler := s.consumerRoute(func(r *http.Request, db *sqlstore.Store, raw []byte) (any, error) {
		return s.consumerPutGoals(r, db, raw, at)
	})
	handler.ServeHTTP(w, r)
}

func (s *Service) consumerRoute(handler consumerHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writing := r.Method != http.MethodGet && r.Method != http.MethodHead
		if p, ok := PrincipalFromContext(r.Context()); writing && ok && p.Scope == "read" {
			writeErr(w, errf(403, "forbidden", false, "insufficient scope"))
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, goals.MaxDocumentBytes))
		if err != nil {
			if maxBytesErr(err) {
				writeErr(w, errf(413, "too_large", false, "request body exceeds 64 KiB"))
			} else {
				writeErr(w, errf(400, "bad_input", false, "could not read request body"))
			}
			return
		}
		if r.Method == http.MethodDelete && r.URL.Path != "/fuel/goals" && len(bytes.TrimSpace(raw)) > 0 {
			if _, err := consumerObject(raw); err != nil {
				consumerError(w, err)
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), s.o.Budget)
		defer cancel()
		r = r.WithContext(ctx)
		var result any
		run := func() error {
			lock, _ := s.itemLocks.LoadOrStore("consumer:routes", &sync.Mutex{})
			mu := lock.(*sync.Mutex)
			mu.Lock()
			defer mu.Unlock()
			if err := ctx.Err(); err != nil {
				return err
			}
			if s.local == nil {
				return errf(503, "busy", true, "consumer store unavailable")
			}
			result, err = handler(r, s.local.db, raw)
			return err
		}
		if writing {
			err = s.consumerWrite(ctx, run)
		} else {
			err = run()
		}
		if err != nil {
			consumerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func consumerError(w http.ResponseWriter, err error) {
	var issues consumerIssues
	var api *apiError
	switch {
	case errors.As(err, &issues):
		writeJSON(w, 422, map[string]any{"error": map[string]any{"code": "invalid", "message": err.Error(), "retryable": false, "issues": issues}})
	case errors.As(err, &api):
		writeErr(w, api)
	case errors.Is(err, sqlstore.ErrConflict):
		writeErr(w, errf(409, "conflict", false, "identity conflicts with a stored entry"))
	default:
		writeErr(w, errf(503, "store_unavailable", true, "consumer storage is unavailable"))
	}
}

// consumerObject rejects duplicate and unknown keys before decoding values.
func consumerObject(raw []byte, allowed ...string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return nil, consumerInvalid("$", "expected a JSON object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, consumerInvalid("$", "invalid JSON")
		}
		key, ok := token.(string)
		if !ok {
			return nil, consumerInvalid("$", "invalid key")
		}
		known := false
		for _, name := range allowed {
			known = known || key == name
		}
		if !known {
			return nil, consumerInvalid(key, "unknown field")
		}
		if _, ok := out[key]; ok {
			return nil, consumerInvalid(key, "duplicate field")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, consumerInvalid(key, "invalid JSON value")
		}
		out[key] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, consumerInvalid("$", "invalid JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, consumerInvalid("$", "trailing JSON")
	}
	return out, nil
}

func consumerDecode(raw []byte, out any) error {
	typ := reflect.TypeOf(out).Elem()
	fields := make([]string, typ.NumField())
	for i := range fields {
		fields[i] = typ.Field(i).Tag.Get("json")
	}
	if _, err := consumerObject(raw, fields...); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return consumerInvalid("$", "invalid field type")
	}
	return nil
}

func consumerLimit(r *http.Request, key string, fallback, max int) (int, error) {
	v, ok := r.URL.Query()[key]
	if !ok {
		return fallback, nil
	}
	if len(v) != 1 {
		return 0, consumerInvalid(key, "expected one integer")
	}
	n, err := strconv.Atoi(v[0])
	if err != nil || n < 1 || n > max {
		return 0, consumerInvalid(key, "integer is outside the allowed range")
	}
	return n, nil
}
