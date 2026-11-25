// Package turnproto defines the opt-in Fuel answer protocol without I/O.
// Call Decode, Validate, Simulate, then DecodeReply. Commit and rendering belong
// to the caller. No result from this package authorizes a database write.
package turnproto

import "encoding/json"

type Profile string

const (
	Minimum      Profile = "minimum"
	Full         Profile = "full"
	AnswerSchema         = "fuel.turn.answer/1"
	MaxBytes             = 128 * 1024
	MaxDepth             = 16
)

type Kind string

const (
	AddKind          Kind = "add"
	FixKind          Kind = "fix"
	RemoveKind       Kind = "remove"
	MoveKind         Kind = "move"
	RelogKind        Kind = "relog"
	SaveDishesKind   Kind = "save_dishes"
	PlanKind         Kind = "plan"
	ProposeGoalsKind Kind = "propose_goals"
	AskKind          Kind = "ask"
)

type Answer struct {
	Schema        string          `json:"schema"`
	ContextID     string          `json:"context_id"`
	ClinicalTopic bool            `json:"clinical_topic"`
	Operations    []Operation     `json:"operations"`
	Reply         json.RawMessage `json:"reply"`
}

// Payload is a value of Add, Fix, Remove, Move, Relog, SaveDishes, Plan,
// ProposeGoals or Ask. Decode and Validate check its kind and shape.
type Operation struct {
	OpID    string `json:"op_id"`
	Kind    Kind   `json:"kind"`
	Payload any    `json:"payload"`
}
type ItemRef struct {
	ItemID     string `json:"item_id"`
	Version    string `json:"version"`
	SelectorID string `json:"selector_id"`
}
type DishRef struct {
	SaveOpID  string  `json:"save_op_id"`
	DishIndex int     `json:"dish_index"`
	UnitCount float64 `json:"unit_count"`
}
type When struct {
	Date string  `json:"date"`
	Time *string `json:"time"`
}
type DuplicateEvidence struct {
	Choice       string   `json:"choice"`
	CandidateIDs []string `json:"candidate_ids"`
	UserSpan     *string  `json:"user_span"`
}

// DishItem carries only values that do not belong to the immutable template.
type DishItem struct {
	SugarG  *float64            `json:"sugar_g"`
	Custom  map[string]*float64 `json:"custom"`
	Details *DishItemDetails    `json:"details"`
}
type DishItemDetails struct {
	PortionBasis string   `json:"portion_basis"`
	ScaleG       *float64 `json:"scale_g"`
	FoodClass    string   `json:"food_class"`
	Assumption   string   `json:"assumption"`
}
type Add struct {
	Template  *DishItem         `json:"-"`
	When      When              `json:"when"`
	Item      Food              `json:"item"`
	Dish      *DishRef          `json:"dish"`
	Duplicate DuplicateEvidence `json:"duplicate"`
}
type Fix struct {
	Target   ItemRef  `json:"target"`
	Change   Change   `json:"change"`
	Evidence Evidence `json:"evidence"`
}
type Remove struct {
	Target ItemRef `json:"target"`
}
type Move struct {
	Targets []ItemRef `json:"targets"`
	When    When      `json:"when"`
}
type Relog struct {
	Source    RelogSource       `json:"source"`
	Scale     float64           `json:"scale"`
	When      When              `json:"when"`
	Duplicate DuplicateEvidence `json:"duplicate"`
}
type SaveDishes struct {
	Title        string `json:"title"`
	PhotoIndexes []int  `json:"photo_indexes"`
	Dishes       []Dish `json:"dishes"`
}
type Plan struct {
	Label   string `json:"label"`
	Date    string `json:"date"`
	Purpose string `json:"purpose"`
	Items   []Food `json:"items"`
}
type ProposeGoals struct {
	BaseRevision string          `json:"base_revision"`
	Document     json.RawMessage `json:"document"`
}
type Ask struct {
	Purpose string   `json:"purpose"`
	Choices []Choice `json:"choices"`
	Missing []string `json:"missing"`
}
type Choice struct {
	SelectorID string `json:"selector_id"`
	ItemID     string `json:"item_id"`
	Label      string `json:"label"`
}
type Change struct {
	Form    string   `json:"form"`
	Value   *float64 `json:"value"`
	Revised *Food    `json:"revised"`
}
type Evidence struct {
	Basis    string   `json:"basis"`
	UserSpan *string  `json:"user_span"`
	PhotoIDs []string `json:"photo_ids"`
}
type RelogSource struct {
	Kind       string  `json:"kind"`
	Key        string  `json:"key"`
	Version    string  `json:"version"`
	SelectorID *string `json:"selector_id"`
}

type Nutrients struct {
	Kcal       float64  `json:"kcal"`
	ProteinG   float64  `json:"protein_g"`
	CarbsG     float64  `json:"carbs_g"`
	FatG       float64  `json:"fat_g"`
	SatFatG    float64  `json:"sat_fat_g"`
	NetCarbsG  *float64 `json:"net_carbs_g"`
	FiberG     *float64 `json:"fiber_g"`
	SugarG     *float64 `json:"sugar_g"`
	CaffeineMG *float64 `json:"caffeine_mg"`
	AlcoholG   *float64 `json:"alcohol_g"`
}
type Food struct {
	Item         string   `json:"item"`
	Kind         string   `json:"kind"`
	PortionG     *float64 `json:"portion_g"`
	VolumeML     *float64 `json:"volume_ml"`
	PortionBasis string   `json:"portion_basis"`
	ScaleG       *float64 `json:"scale_g"`
	StapleKey    *string  `json:"staple_key"`
	FoodClass    string   `json:"food_class"`
	Nutrients
	Custom     map[string]*float64 `json:"custom"`
	Levers     *LegacyLevers       `json:"levers"`
	Assumption string              `json:"assumption"`
}
type LegacyLevers struct {
	PsylliumG     *float64 `json:"psyllium_g"`
	BetaGlucanG   *float64 `json:"beta_glucan_g"`
	NutsG         *float64 `json:"nuts_g"`
	PulsesG       *float64 `json:"pulses_g"`
	PlantProteinG *float64 `json:"plant_protein_g"`
	BrewMethod    *string  `json:"brew_method"`
}
type Unit struct {
	Label  string   `json:"label"`
	Plural string   `json:"plural"`
	G      *float64 `json:"g"`
	ML     *float64 `json:"ml"`
}

// DishNutrients holds template values. Item-only metrics stay on Food.
type DishNutrients struct {
	Kcal       float64  `json:"kcal"`
	ProteinG   float64  `json:"protein_g"`
	CarbsG     float64  `json:"carbs_g"`
	FatG       float64  `json:"fat_g"`
	SatFatG    float64  `json:"sat_fat_g"`
	NetCarbsG  *float64 `json:"net_carbs_g"`
	FiberG     *float64 `json:"fiber_g"`
	CaffeineMG *float64 `json:"caffeine_mg"`
	AlcoholG   *float64 `json:"alcohol_g"`
}

func (n Nutrients) DishValues() DishNutrients {
	return DishNutrients{n.Kcal, n.ProteinG, n.CarbsG, n.FatG, n.SatFatG, n.NetCarbsG, n.FiberG, n.CaffeineMG, n.AlcoholG}
}

func (n DishNutrients) nutrients() Nutrients {
	return Nutrients{Kcal: n.Kcal, ProteinG: n.ProteinG, CarbsG: n.CarbsG, FatG: n.FatG, SatFatG: n.SatFatG, NetCarbsG: n.NetCarbsG, FiberG: n.FiberG, CaffeineMG: n.CaffeineMG, AlcoholG: n.AlcoholG}
}

type Dish struct {
	Name       string        `json:"name"`
	Kind       string        `json:"kind"`
	PhotoIndex int           `json:"photo_index"`
	X          *float64      `json:"x"`
	Y          *float64      `json:"y"`
	Unit       Unit          `json:"unit"`
	PerUnit    DishNutrients `json:"per_unit"`
	Levers     *LegacyLevers `json:"levers"`
}

type Reply struct {
	Parts   []ReplyPart `json:"parts"`
	Widgets []string    `json:"widgets"`
}

// ReplyPart holds either TextPart or NumbersPart.
type ReplyPart interface{ replyPart() }
type TextPart struct {
	Kind     string     `json:"kind"`
	Template string     `json:"template"`
	Text     *string    `json:"text"`
	Refs     []ClaimRef `json:"refs"`
}

func (TextPart) replyPart() {}

type NumbersPart struct {
	Kind   string       `json:"kind"`
	Source NumberSource `json:"source"`
}

func (NumbersPart) replyPart() {}

type ClaimRef struct {
	Kind      string  `json:"kind"`
	Key       string  `json:"key"`
	ItemIndex *int    `json:"item_index"`
	Metric    *string `json:"metric"`
	Field     string  `json:"field"`
}
type NumberSource struct {
	Kind    string   `json:"kind"`
	Key     string   `json:"key"`
	Metrics []string `json:"metrics"`
}

type Issue struct {
	Path    string
	Code    string
	Message string
}

func (e Issue) Error() string { return e.Path + ": " + e.Code + ": " + e.Message }

// Context contains trusted pre-call facts. Maps must be account scoped.
// Candidate construction, natural-language evidence and target evaluation
// belong to the caller. Absent authorization fails closed.
type Context struct {
	ID                string
	Profile           Profile
	Mode              string
	Today             string
	Message           string
	GoalsRevision     string
	TimeZones         map[string]bool   // Caller-validated IANA zone names for goals proposals.
	Metrics           map[string]Metric // Includes retained inactive definitions.
	Items             map[string]Item   // Keys can be aliases; Item.ID is the canonical identity.
	Selectors         map[string]Selector
	Recent            map[string]Source
	Plans             map[string]FrozenPlan
	Staples           map[string]Staple
	Dates             map[string]DateContext
	PhotoIDs          []string
	EvidencePhotoIDs  []string
	PhotoLog          bool
	TextFoods         []string // Caller-checked food names explicitly named by the caption.
	RequiredDishNames []string // Countable or spoonable visible foods, selected by code.
	DuplicateSets     []DuplicateSet
	ServingEvidence   []ServingEvidence
	MoreTargets       map[string]bool
	NewMeasurements   map[string]float64 // Code checked an explicit replacement scale reading.
	Limits            Limits
}
type Metric struct {
	Unit     string
	Describe string
	Active   bool
}
type Limits struct {
	Operations      int
	NewItems        int
	MutationTargets int
	Dishes          int
}
type Selector struct {
	Candidates []string
	Resolved   []string // The intersection of all user constraints.
	Complete   bool
	Group      bool // A move must name exactly the resolved group.
}
type DateContext struct {
	TargetsAvailable bool
	Projected        bool
}
type Association struct {
	SaveOpID string
	SpreadID string
	DishID   string
	Unit     Unit
	Count    float64
}
type Item struct {
	ID           string
	Version      string
	When         When
	Base         Food // The current revision base, before serving adjustments.
	Food         Food // The current effective values.
	Share        float64
	FuelOwned    bool
	Hidden       bool
	AllowedForms []string // Required for imported deterministic fixes.
	CanMove      bool     // Required for imported moves.
	CanRemove    bool     // Required for imported removals.
	Dish         *Association
	PhotoIDs     []string
}
type Source struct {
	Version  string
	Item     Item
	Selected bool
}
type FrozenPlan struct {
	Version       string
	Purpose       string
	Items         []Item
	Selected      bool
	Consumed      bool
	ConfirmedMeal bool // Code checked a unique confirmation of this meal.
}
type Staple struct {
	Per100G    Food
	CarbsBasis string
}
type DuplicateSet struct {
	Name         string // Canonical food name, using NameKey.
	Date         string
	CandidateIDs []string // Includes the independent Telegram guard.
	Complete     bool
	Unresolved   bool // Includes incomparable photo-only Telegram input.
}
type ServingEvidence struct {
	Name         string
	Date         string
	Span         string // Code checked that this literal span means more of this food.
	CandidateIDs []string
	Confirmed    bool // Code resolved a stored pending duplicate question.
}

// Normalized is an immutable validated snapshot. It has no public constructor.
type Normalized struct {
	validated  bool
	operations []Operation
	context    Context
	clinical   bool
}

func (n *Normalized) Operations() []Operation {
	if n == nil {
		return nil
	}
	return cloneOperations(n.operations)
}

// MarshalJSON keeps the original add shape readable alongside compact dish items.
func (a Add) MarshalJSON() ([]byte, error) {
	type plain Add
	if a.Template == nil {
		return json.Marshal(plain(a))
	}
	var duplicate *DuplicateEvidence
	if a.Duplicate.Choice != "no_candidate" || len(a.Duplicate.CandidateIDs) != 0 || a.Duplicate.UserSpan != nil {
		duplicate = &a.Duplicate
	}
	return json.Marshal(struct {
		When      When               `json:"when"`
		Item      *DishItem          `json:"item"`
		Dish      *DishRef           `json:"dish"`
		Duplicate *DuplicateEvidence `json:"duplicate"`
	}{a.When, a.Template, a.Dish, duplicate})
}
func (a *Add) UnmarshalJSON(raw []byte) error {
	type plain Add
	var wire struct {
		Item json.RawMessage `json:"item"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(wire.Item, &fields); err != nil {
		return err
	}
	var out plain
	if err := json.Unmarshal(raw, &out); err != nil {
		return err
	}
	if _, ok := fields["details"]; ok {
		out.Template = &DishItem{}
		if out.Duplicate.Choice == "" {
			out.Duplicate = DuplicateEvidence{Choice: "no_candidate", CandidateIDs: []string{}}
		}
		if err := json.Unmarshal(wire.Item, out.Template); err != nil {
			return err
		}
	}
	*a = Add(out)
	return nil
}
