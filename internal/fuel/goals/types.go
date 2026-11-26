package goals

const Schema = "fuel.goals/1"

type Doc struct {
	// SafetyFacts comes from account metadata and is never part of the document.
	Ineligible   bool          `json:"-"`
	SafetyFacts  *Facts        `json:"-"`
	Schema       string        `json:"schema"`
	Updated      string        `json:"updated,omitempty"`
	TZ           string        `json:"tz,omitempty"`
	EatingWindow *EatingWindow `json:"eating_window,omitempty"`
	Profile      *Profile      `json:"profile,omitempty"`
	Energy       *Energy       `json:"energy,omitempty"`
	Metrics      []Metric      `json:"metrics,omitempty"`
	Targets      []Target      `json:"targets,omitempty"`
	Notes        string        `json:"notes,omitempty"`
}

type EatingWindow struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type Profile struct {
	Sex               string   `json:"sex,omitempty"`
	BirthYear         *int     `json:"birth_year,omitempty"`
	HeightCm          *float64 `json:"height_cm,omitempty"`
	WeightKg          *float64 `json:"weight_kg,omitempty"`
	ReferenceWeightKg *float64 `json:"reference_weight_kg,omitempty"`
}

type Energy struct {
	Mode         string   `json:"mode"`
	BaselineKcal *float64 `json:"baseline_kcal"`
	Basis        string   `json:"basis,omitempty"`
}

type Metric struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Unit     string `json:"unit"`
	Describe string `json:"describe"`
}

type Target struct {
	Metric    string   `json:"metric"`
	Kind      string   `json:"kind"`
	Value     Value    `json:"value"`
	Period    string   `json:"period,omitempty"`
	Tolerance *float64 `json:"tolerance,omitempty"`
	When      *When    `json:"when,omitempty"`
}

type Value struct {
	Abs         *float64 `json:"abs,omitempty"`
	PerKg       *float64 `json:"per_kg,omitempty"`
	EnergyFrac  *float64 `json:"energy_frac,omitempty"`
	Per1000Kcal *float64 `json:"per_1000kcal,omitempty"`
	OfEnergy    *float64 `json:"of_energy,omitempty"`
}

type When struct {
	WorkoutMinutesMin int `json:"workout_minutes_min"`
}

type Issue struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Input struct {
	Weights        []WeightObservation
	Date           string
	WeightKg       *float64
	WorkoutKcal    float64
	WorkoutMinutes float64
	Intake         map[string]float64
	WeekIntake     map[string]float64
	Unknown        map[string]int
}

const EnergySuspendedSentence = "Energy goals are unavailable under age 18; please discuss nutrition goals with a clinician. If your age was entered by mistake, ask the person who runs this Fuel server to reset it."

type Result struct {
	Suspended        bool     `json:"suspended,omitempty"`
	SuspensionReason string   `json:"suspension_reason,omitempty"`
	EnergyKcal       *float64 `json:"energy_kcal"`
	States           []State  `json:"states"`
}

type State struct {
	Suspended         bool     `json:"suspended,omitempty"`
	SuspensionReason  string   `json:"suspension_reason,omitempty"`
	AdjustedForSafety bool     `json:"adjusted_for_safety,omitempty"`
	Metric            string   `json:"metric"`
	Label             string   `json:"label"`
	Unit              string   `json:"unit"`
	Kind              string   `json:"kind"`
	Period            string   `json:"period"`
	Target            *float64 `json:"target,omitempty"`
	Low               *float64 `json:"low,omitempty"`
	High              *float64 `json:"high,omitempty"`
	Consumed          float64  `json:"consumed"`
	Status            string   `json:"status,omitempty"`
	Basis             string   `json:"basis"`
	Unresolved        string   `json:"unresolved,omitempty"`
	UnknownItems      int      `json:"unknown_items"`
}

type FixedMetric struct {
	ID           string
	Label        string
	Unit         string
	EnergyFactor float64
}

var fixedMetrics = [...]FixedMetric{
	{"kcal", "Energy", "kcal", 0},
	{"protein_g", "Protein", "g", 4},
	{"carbs_g", "Carbohydrate", "g", 4},
	{"net_carbs_g", "Net carbohydrate", "g", 4},
	{"fat_g", "Fat", "g", 9},
	{"sat_fat_g", "Saturated fat", "g", 9},
	{"fiber_g", "Fibre", "g", 0},
	{"sugar_g", "Sugar", "g", 4},
	{"water_ml", "Water", "ml", 0},
	{"caffeine_mg", "Caffeine", "mg", 0},
	{"alcohol_g", "Alcohol", "g", 7},
}

// FixedMetrics returns a copy of the fixed metric table.
func FixedMetrics() []FixedMetric { return append([]FixedMetric(nil), fixedMetrics[:]...) }

func metricInfo(doc Doc, id string) (FixedMetric, bool) {
	for _, m := range fixedMetrics {
		if m.ID == id {
			return m, true
		}
	}
	for _, m := range doc.Metrics {
		if m.ID == id {
			return FixedMetric{ID: m.ID, Label: m.Label, Unit: m.Unit}, true
		}
	}
	return FixedMetric{}, false
}

func number(v float64) *float64 { return &v }
func period(t Target) string {
	if t.Period == "" {
		return "day"
	}
	return t.Period
}
