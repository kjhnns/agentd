package fuel

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/goals"
	"github.com/kjhnns/agentd/internal/fuel/sqlstore"
)

// snapshotGoals holds consumer inputs captured for one snapshot computation.
type snapshotGoals struct {
	doc      goals.Doc
	weights  []sqlstore.Weight
	workouts map[string]sqlstore.WorkoutDay
}

// loadSnapshotGoals leaves the legacy input untouched unless goals are enabled.
func (s *Service) loadSnapshotGoals(in *snapInput) error {
	if !s.o.Consumer || in.goals != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.o.Budget)
	defer cancel()
	doc, _, err := s.consumerGoals(ctx)
	if err != nil || doc == nil {
		return err
	}
	from, through := dateAdd(in.date, -31), in.date
	g := &snapshotGoals{doc: *doc, workouts: map[string]sqlstore.WorkoutDay{}}
	// Seed historical evaluation with the newest weight before the window.
	weight, err := s.local.db.NewestWeight(ctx, dateAdd(from, -1))
	if err == nil {
		g.weights = append(g.weights, weight)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	weights, err := s.local.db.ListWeights(ctx, from, through)
	if err != nil {
		return err
	}
	g.weights = append(g.weights, weights...)
	workouts, err := s.local.db.ListWorkouts(ctx, from, through)
	if err != nil {
		return err
	}
	for _, w := range workouts {
		day := g.workouts[w.RecordDate]
		day.Kcal += w.Kcal
		day.Minutes += w.Minutes
		g.workouts[w.RecordDate] = day
	}
	in.goals = g
	return nil
}

// goalsItemValue reads sugar_g and custom metric values from stored item data.
// Corrections use the same fields for deltas; absent and null remain unknown.
func goalsItemValue(data map[string]any, metric string) (float64, bool) {
	if strings.HasPrefix(metric, "x_") {
		data, _ = data["custom"].(map[string]any)
	}
	v, ok := data[metric].(float64)
	return v, ok && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func goalsItemAmount(g *group, metric string) (float64, bool) {
	if g.c.undone {
		return 0, true
	}
	var sum float64
	known := false
	for _, r := range g.rows {
		// A revision supplies a new absolute base, even for an unknown original.
		if reason, _ := r.Data["reason"].(string); reason == "revise" || reason == "recalibrate" {
			if meta, ok := r.Data["recalibrated"].(map[string]any); ok {
				if to, ok := meta["to"].(map[string]any); ok {
					sum, known = goalsItemValue(to, metric)
					continue
				}
			}
		}
		v, ok := goalsItemValue(r.Data, metric)
		if !isCorrection(r) {
			sum, known = v, ok
		} else if !ok {
			known = false
		} else if known {
			sum += v
		}
	}
	return math.Max(0, sum), known
}

// goalsIntake sums active items without changing legacy nutrient reduction.
func goalsIntake(doc goals.Doc, rows []Value) (map[string]float64, map[string]int) {
	tot := totalsFromRows(rows)
	intake, unknown := map[string]float64{}, map[string]int{}
	for _, m := range goals.FixedMetrics() {
		intake[m.ID] = float64(tot.Sum[m.ID]) / 10
		unknown[m.ID] = tot.Unknown[m.ID]
	}
	fl, caf, alc := intakeSums(rows)
	intake["water_ml"], intake["caffeine_mg"], intake["alcohol_g"] = float64(fl)/10, float64(caf)/10, float64(alc)/10
	metrics := []string{"sugar_g"}
	for _, m := range doc.Metrics {
		metrics = append(metrics, m.ID)
	}
	for _, metric := range metrics {
		intake[metric], unknown[metric] = 0, 0
	}
	for _, g := range groupRows(rows) {
		for _, metric := range metrics {
			if value, ok := goalsItemAmount(g, metric); ok {
				intake[metric] += value
			} else {
				unknown[metric]++
			}
		}
	}
	return intake, unknown
}

func (in *snapInput) goalsResult(date string) goals.Result {
	g := in.goals
	rows, _ := in.rowsFor(date)
	intake, unknown := goalsIntake(g.doc, rows)
	week, weekUnknown := map[string]float64{}, map[string]int{}
	for d := mondayOf(date); d <= date; d = dateAdd(d, 1) {
		r, _ := in.rowsFor(d)
		sums, counts := goalsIntake(g.doc, r)
		for key, v := range sums {
			week[key] += v
		}
		for key, n := range counts {
			weekUnknown[key] += n
		}
	}
	var weight *float64
	for _, w := range g.weights {
		if w.RecordDate <= date {
			weight = fptr(w.Kg)
		}
	}
	workout := g.workouts[date]
	input := goals.Input{Date: date, WeightKg: weight, WorkoutKcal: workout.Kcal, WorkoutMinutes: float64(workout.Minutes),
		Intake: intake, WeekIntake: week, Unknown: unknown}
	result := goals.Evaluate(g.doc, input)
	// Evaluate has one unknown map, so evaluate week states with week counts.
	input.Unknown = weekUnknown
	weekResult := goals.Evaluate(g.doc, input)
	for i := range result.States {
		if result.States[i].Period == "week" {
			result.States[i] = weekResult.States[i]
		}
	}
	return result
}

func (in *snapInput) goalsPace(date string) (*Targets, float64, float64) {
	t := *in.targets
	if in.goals.doc.TZ != "" {
		t.loc, _ = time.LoadLocation(in.goals.doc.TZ)
	}
	if w := in.goals.doc.EatingWindow; w != nil {
		t.startMin, _ = parseHHMM(w.Start)
		t.endMin, _ = parseHHMM(w.End)
	}
	minute := float64(24 * 60)
	if date == in.now.In(t.loc).Format("2006-01-02") {
		now := in.now.In(t.loc)
		minute = float64(now.Hour()*60+now.Minute()) + float64(now.Second())/60
	}
	return &t, minute, elapsedFrac(&t, minute)
}

func goalsMacro(st goals.State, elapsed float64, legacy bool) MacroState {
	m := MacroState{Key: st.Metric, Label: st.Label, Unit: st.Unit, Kind: st.Kind, Consumed: st.Consumed,
		UnknownRows: st.UnknownItems, UnknownItems: st.UnknownItems, Target: st.Target, Status: st.Status, Unresolved: st.Unresolved}
	if m.Target != nil && m.Kind != "cap" {
		m.PaceTargetNow = fptr(round1(*m.Target * elapsed))
	}
	if legacy {
		if m.Kind == "range" {
			m.Kind = "pace"
		}
		m.Status = statusFor(m.Kind, m.Consumed, m.Target, m.PaceTargetNow)
	} else if m.Target == nil {
		m.Status = "on_pace"
	}
	return m
}

func goalsScore(states []goals.State, use func(goals.State) bool) DayScore {
	var score DayScore
	for _, st := range states {
		if st.Period == "day" && st.Target != nil && use(st) {
			score.Of++
			if st.Status == "ok" {
				score.Hit++
			}
		}
	}
	return score
}

func (in *snapInput) goalsDayType(date string) string {
	if in.goals.workouts[date].Minutes > 0 {
		return "training"
	}
	return "rest"
}

func (in *snapInput) fillGoalsSnapshot(s *Snapshot) {
	if in.goals == nil {
		return
	}
	result := in.goalsResult(in.date)
	t, minute, elapsed := in.goalsPace(in.date)
	day, week := map[string]goals.State{}, map[string]goals.State{}
	s.Budgets = []Budget{}
	var paced []MacroState
	for _, st := range result.States {
		if st.Period == "week" {
			week[st.Metric] = st
			continue
		}
		day[st.Metric] = st
		basis := st.Basis
		s.Budgets = append(s.Budgets, Budget{MacroState: goalsMacro(st, elapsed, false), Basis: &basis, Low: st.Low, High: st.High})
		paced = append(paced, goalsMacro(st, elapsed, true))
	}
	for i, m := range s.Macros {
		if st, ok := day[m.Key]; ok {
			s.Macros[i] = goalsMacro(st, elapsed, true)
		} else {
			s.Macros[i].Target, s.Macros[i].PaceTargetNow, s.Macros[i].Status = nil, nil, "on_pace"
		}
	}
	for i, m := range s.Intake {
		key := m.Key
		if key == "fluids_ml" {
			key = "water_ml"
		}
		st, ok := day[key]
		if key == "alcohol_g_week" {
			st, ok = week["alcohol_g"]
		}
		if ok {
			s.Intake[i] = goalsMacro(st, elapsed, true)
			s.Intake[i].Key = m.Key
			if st.Period == "week" {
				s.Intake[i].PaceTargetNow = nil
			}
		} else {
			s.Intake[i].Target, s.Intake[i].PaceTargetNow, s.Intake[i].Status = nil, nil, "on_pace"
		}
	}
	s.DayType, s.DayClass = in.goalsDayType(in.date), "unknown"
	s.Energy = EnergyState{State: "formula", Target: result.EnergyKcal, Calibration: CalibResult{State: "off"}}
	s.BudgetScore = goalsScore(result.States, func(goals.State) bool { return true })
	s.DayScore = goalsScore(result.States, func(st goals.State) bool {
		for _, m := range macroDefs {
			if m.key == st.Metric {
				return true
			}
		}
		return false
	})
	s.NextAction, s.BudgetNextAction = nil, nil
	if in.date == in.today() {
		use := func(m MacroState) bool { return m.Kind == "floor" && m.Unit == "g" }
		s.NextAction = nextActionOf(t, s.Macros, minute, use)
		s.BudgetNextAction = nextActionOf(t, paced, minute, use)
	}
	streak := func(key string) int {
		passed := func(date string) bool {
			rows, loaded := in.rowsFor(date)
			if !loaded || len(groupRows(rows)) == 0 {
				return false
			}
			for _, st := range in.goalsResult(date).States {
				if st.Period == "day" && st.Metric == key {
					return st.Status == "ok"
				}
			}
			return false
		}
		n := 0
		for i := 1; i <= 30 && passed(dateAdd(in.date, -i)); i++ {
			n++
		}
		if passed(in.date) {
			n++
		}
		return n
	}
	s.Streaks = Streaks{Protein: streak("protein_g"), SatFat: streak("sat_fat_g"), Fiber: streak("fiber_g")}
	body := []Value{}
	for _, w := range in.goals.weights {
		body = append(body, Value{RecordDate: w.RecordDate, Data: map[string]any{"weight_kg": w.Kg}})
	}
	s.Weight, _ = bodyTrends(body, in.date, in.targets.loc)
	s.Progress.Weight.Avg7Kg, s.Progress.Weight.Delta7Kg = s.Weight.Avg7Kg, s.Weight.Delta7Kg
	missing := []string{}
	for _, key := range s.Missing {
		if key != "strava_stale" && key != "weight" {
			missing = append(missing, key)
		}
	}
	if s.Weight.Avg7Kg == nil {
		missing = append(missing, "weight")
	}
	s.Missing = missing
}

// fillGoalsWeek exposes explicit week targets without inventing daily quotas.
func (in *snapInput) fillGoalsWeek(v *WeekView) {
	if in.goals == nil {
		return
	}
	_, _, elapsed := in.goalsPace(in.date)
	share := 0.0
	for d := mondayOf(in.date); d < in.date; d = dateAdd(d, 1) {
		share++
	}
	share += elapsed
	v.Week.Budgets, v.Last7.Budgets = []WeekBudget{}, []PeriodBudget{}
	for _, st := range in.goalsResult(in.date).States {
		if st.Period != "week" {
			continue
		}
		period := func(days []WeekDay) PeriodBudget {
			p := PeriodBudget{Key: st.Metric, Label: st.Label, Unit: st.Unit, Kind: st.Kind, Days: []DayCell{}}
			for _, day := range days {
				cell := DayCell{Date: day.Date, Result: "none"}
				if day.Date <= in.date {
					rows, _ := in.rowsFor(day.Date)
					intake, unknown := goalsIntake(in.goals.doc, rows)
					cell.Actual, cell.UnknownRows = fptr(intake[st.Metric]), unknown[st.Metric]
					p.Consumed += *cell.Actual
					p.UnknownRows += cell.UnknownRows
				} else {
					cell.Result = "future"
				}
				p.Days = append(p.Days, cell)
			}
			return p
		}
		b := WeekBudget{PeriodBudget: period(v.Week.Days), Target: st.Target,
			UnknownItems: st.UnknownItems, Unresolved: st.Unresolved, Status: st.Status}
		if st.Target != nil {
			b.Remaining = fptr(round1(*st.Target - st.Consumed))
			b.PaceNow = fptr(round1(*st.Target * share / 7))
		}
		v.Week.Budgets = append(v.Week.Budgets, b)
		v.Last7.Budgets = append(v.Last7.Budgets, period(v.Last7.Days))
	}
	for _, days := range [][]WeekDay{v.Week.Days, v.Last7.Days} {
		for i := range days {
			days[i].DayType, days[i].DayClass = in.goalsDayType(days[i].Date), "unknown"
		}
	}
	missing := []string{}
	for _, key := range v.Missing {
		if key != "strava_stale" && key != "day_class_unset" {
			missing = append(missing, key)
		}
	}
	v.Missing = missing
}
