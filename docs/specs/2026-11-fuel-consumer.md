# Fuel consumer contract (2026-11)

Binding text for the multi-account Fuel service. Plan and reasons: the wiki page
fuel-consumer-plan-2026-11. The older contract docs/specs/2026-10-fuel-api.md stays valid
for every route and rule that this file does not change.

Rules for every part: Go standard library plus the two modules the repo already has. No
new dependency. Short active sentences in comments. Never the em-dash character.

Order of work (peer review of 2026-11-25): everything in this file is ADDED first, with
the new behaviour off by default. No existing route, response field or stored format
changes or goes away until a new app build is out and the owner has switched. Build 57 of
the app must keep decoding every response of the server.

## C1. Terms

- account: one user of the service. Every stored row and file belongs to one account.
- token: a random secret that resolves to exactly one account and one scope.
- goals document: one JSON document per account, schema `fuel.goals/1`.
- fixed metric: one of `kcal`, `protein_g`, `carbs_g`, `net_carbs_g`, `fat_g`, `sat_fat_g`,
  `fiber_g`, `sugar_g`, `water_ml`, `caffeine_mg`, `alcohol_g`.
- custom metric: a metric that the goals document defines; the model estimates it per item.

## C2. Goals document (package internal/fuel/goals, pure, no I/O)

### C2.1 Schema

```json
{
  "schema": "fuel.goals/1",
  "updated": "2026-11-25",
  "tz": "Europe/Zurich",
  "eating_window": {"start": "07:00", "end": "20:30"},
  "profile": {"sex": "male", "birth_year": 1988, "height_cm": 183, "weight_kg": 78, "reference_weight_kg": 80},
  "energy": {"mode": "baseline_plus_workouts", "baseline_kcal": 2600, "basis": "text"},
  "metrics": [
    {"id": "x_nuts_g", "label": "Nuts", "unit": "g", "describe": "Grams of tree nuts and peanuts in the item."}
  ],
  "targets": [
    {"metric": "kcal", "kind": "range", "value": {"of_energy": 1.0}, "tolerance": 0.1},
    {"metric": "protein_g", "kind": "floor", "value": {"per_kg": 2.0}},
    {"metric": "sat_fat_g", "kind": "cap", "value": {"energy_frac": 0.07}},
    {"metric": "fiber_g", "kind": "floor", "value": {"per_1000kcal": 14}},
    {"metric": "carbs_g", "kind": "floor", "value": {"per_kg": 5}, "when": {"workout_minutes_min": 45}},
    {"metric": "alcohol_g", "kind": "cap", "value": {"abs": 30}, "period": "week"},
    {"metric": "x_nuts_g", "kind": "floor", "value": {"abs": 210}, "period": "week"}
  ],
  "notes": "free text for the model, at most 500 characters"
}
```

- `schema` is required and must be exactly `fuel.goals/1`. Every other key is optional.
  Unknown keys are an error (strict decoding).
- `tz` is an IANA zone name (checked with time.LoadLocation). `eating_window` has `start`
  and `end` as HH:MM with start before end. Both are data for the caller (day boundary and
  pace); this package only validates them.
- `profile`: `sex` is `male`, `female` or `other`. `reference_weight_kg` (bounds as
  `weight_kg`) is a fixed mass for `per_kg` targets.
- `energy.mode`: `fixed` or `baseline_plus_workouts`. `baseline_kcal` is required when the
  `energy` block exists.
- Size: a goals document is at most 64 KiB of JSON. A longer input is refused before any
  parsing. The same limit holds for the input of the conversion (C2.4).
- A custom metric is immutable in meaning: its `unit` and `describe` never change once the
  id exists in an account. A different unit or meaning needs a new id. `label` may change.
  (The store keeps the first definition of every id; a document that redefines an id is
  refused by the caller that knows the stored definitions. This package offers
  `CompatibleWith(old, new Doc) []Issue` for that check.)
- `metrics`: at most 8. `id` matches `^x_[a-z0-9_]{1,24}$` and is unique. `unit` is one of
  `g`, `mg`, `ml`, `count`, `servings`. `label` has 1 to 24 characters, `describe` 1 to 200.
- `targets`: at most 24. `metric` is a fixed metric or a defined custom metric. `kind` is
  `floor`, `cap` or `range`. `period` is `day` (default) or `week`. `tolerance` is allowed
  only with `range` (default 0.1, bounds 0 to 0.5).
- `value` holds exactly one of:
  - `abs`: the number itself, in the unit of the metric.
  - `per_kg`: times the body weight in kg.
  - `energy_frac`: a share of the energy of the day, converted to grams with the factor of
    the metric: protein, carbs, net carbs and sugar 4, fat and saturated fat 9, alcohol 7
    kcal per gram. An error for any other metric.
  - `per_1000kcal`: times the energy of the day divided by 1000.
  - `of_energy`: times the energy of the day. Only for the metric `kcal`.
- `when`: only `{"workout_minutes_min": N}` (N from 1 to 600) and only with period `day`.
- Several targets may name the same metric and period. On a given day the applicable one
  is the conditional target with the highest threshold that the day meets; if none
  matches, the target with no `when`; if there is none, the metric has no target that day.
  Two targets with the same metric, period and threshold (or both with no `when`) are an
  error.

### C2.2 Validation

`Validate(doc) (errors, warnings []Issue)`; `Issue{Path, Code, Message}`.

Errors (the document is refused): every rule of C2.1, and these bounds: `weight_kg` 30 to
300, `height_cm` 100 to 250, `birth_year` 1900 to the current year, `baseline_kcal` 800 to
6000, `abs` from 0 to the metric maximum (kcal 8000 per day; gram metrics 1000 per day;
`water_ml` 10000; `caffeine_mg` 1500; week targets seven times these), `per_kg` 0 to 10,
`energy_frac` 0 to 1, `per_1000kcal` 0 to 200, `of_energy` 0.3 to 2.

Warnings (the document loads; the client shows the text):
- `energy_below_bmr`: the profile is complete and `baseline_kcal` is below the basal rate
  by Mifflin-St Jeor (male: 10 w + 6.25 h - 5 age + 5; female: the same - 161; other: the
  mean of the two).
- `protein_low` (under 0.6 g per kg) and `protein_high` (over 3.0 g per kg), when the
  protein target resolves.
- `deficit_high`: the kcal target resolves under 75 percent of `baseline_kcal`.
- `fiber_low`: a fibre floor under 10 g a day.
- `sat_fat_high`: a saturated fat cap over 15 percent of the energy.
- `minor`: the age is under 18.

### C2.3 Evaluation

`Evaluate(doc, in) Result`, pure.

Input: date; `WeightKg *float64` (the newest weight entry). The mass for `per_kg` is the
first that exists of: `profile.reference_weight_kg`, `WeightKg`, `profile.weight_kg`; `WorkoutKcal`, `WorkoutMinutes` of the day; `Intake map[metric]float64` (the day);
`WeekIntake map[metric]float64` (Monday up to and including the date).

Result: `EnergyKcal *float64` and one state per applicable target, in document order.

- Energy of the day: nil with no `energy` block; `baseline_kcal` with mode `fixed`;
  `baseline_kcal + WorkoutKcal` with mode `baseline_plus_workouts`.
- Day target: `abs` as given; `per_kg` times weight; `energy_frac` times energy divided by
  the factor; `per_1000kcal` times energy / 1000; `of_energy` times energy.
- Week target: `abs` is the number for the week. A relative form resolves to the day
  number of the date times 7.
- A value that needs a weight or an energy that is absent is `unresolved` with a reason
  (`no_weight`, `no_energy`); it has no number and no status.
- State fields: `metric`, `label`, `unit`, `kind`, `period`, `target` (for a range: the
  centre), `low` and `high` (range only), `consumed`, `status`, `basis` (a short text such
  as "2.0 g per kg x 78 kg"), `unresolved`.
- Status: floor: `ok` when consumed is at or above the target, else `under`. Cap: `ok` when
  at or below, else `over`. Range: `under`, `ok`, `over`. Pace within a day is not part of
  this package.
- Labels and units of fixed metrics come from one table in this package.
- Unknown values: `Intake` and `WeekIntake` hold sums of known values. A second input map
  `Unknown map[metric]int` counts the items of the day that have no value for a metric (a
  custom metric that the item predates, sugar on an old item). The state carries
  `unknown_items`; with a cap or a range and `unknown_items` above 0 the status `ok` becomes
  `ok_incomplete`.
- Rounding: targets round to 1 decimal for gram metrics and to whole numbers for kcal, ml
  and mg, half away from zero. `consumed` is not rounded here.

### C2.4 Conversion of the old targets file

`FromTargetsV2(raw []byte) (Doc, notes []string, err error)` reads a schema 2 targets file
(internal/fuel/targets.go, targets_v2.go) and returns the nearest goals document: protein,
fibre, water, caffeine as absolute targets; the saturated fat budget as a cap with
`energy_frac`; the rest kcal value as `energy.baseline_kcal` with mode
`baseline_plus_workouts` and a kcal range `of_energy` 1.0; the carbohydrate values per kg
with their class minutes as conditional floors; `alcohol_g_week` as a week cap; each lever
with a reference as a custom metric with a floor. The `describe` text of a converted lever
keeps the legacy definition exactly (for nuts: tree nuts only, no peanuts, no seeds; read
the lever rules in internal/fuel/model.go and levers.go). `notes` lists every key that has no
place in the document (strength sessions, weight band, eating window, deficit,
calibration, activity factors). It never fails on an unknown key; it notes it.

## C3. Accounts (package internal/fuel/accounts)

One SQLite database `accounts.sqlite` (WAL, foreign keys on), opened with the module the
repo has. Tables:

- `accounts(id TEXT PRIMARY KEY, created_at, status, apple_sub TEXT UNIQUE, email)`;
  `id` is `ac_` plus 20 hex characters; `status` is `active`, `disabled` or `deleted`.
- `tokens(id TEXT PRIMARY KEY, account_id, name, kind, scope, hash BLOB UNIQUE, created_at,
  last_used_at, revoked_at)`; `kind` is `app`, `api` or `web`; `scope` is `full` or `read`.
- `link_codes(code_hash BLOB PRIMARY KEY, account_id, purpose, created_at, expires_at,
  used_at)`; `purpose` is `web` or `telegram`.
- `telegram_links(telegram_user_id INTEGER PRIMARY KEY, account_id, linked_at)`.
- `apple_revocations(id INTEGER PRIMARY KEY, account_id, created_at, done_at, attempts,
  last_error)`: a queue of Apple token revocations that still have to succeed.
- `usage(account_id, day TEXT, turns INTEGER, photo_turns INTEGER, PRIMARY KEY(account_id, day))`.

Behaviour:

- A token is `fuel_` plus 40 hex characters from crypto/rand. Only its SHA-256 is stored.
  The plain token is returned once, by the create call.
- `Resolve(token)` returns the account, the scope and the token id for an active account
  and a token that is not revoked; any other case is one error value with no detail.
  It reads without the writer lock. It takes a write transaction only when `last_used_at`
  is older than a minute, and a failed timestamp write never fails the resolution.
- A link code has 8 characters of the alphabet `ABCDEFGHJKMNPQRSTUVWXYZ23456789`, lives 10
  minutes and works once. Only its hash is stored. Redeeming needs the right purpose.
- A Telegram user id links to one account. A new link replaces the old one.
- `AddUsage(account, day, photo)` and `CheckQuota(account, day, Limits{Turns, PhotoTurns})`.
- `Disable`, `Enable`, `Delete`. Delete sets the status, revokes every token and removes
  the links and open codes in one transaction. Removing the data directory is the caller's
  job.
- `AccountDir(root, id)` returns `root/accounts/<id>` and refuses an id that does not match
  the id format.

Sign in with Apple: `VerifyAppleIdentityToken(ctx, token, audience, keys, now) (sub, email
string, err error)`. The token is a JWT signed with RS256. The key comes from a `KeySource`
by the `kid` of the header; the HTTP implementation reads
`https://appleid.apple.com/auth/keys` and caches it for 24 hours. Checks: algorithm RS256
only, signature, `iss` equals `https://appleid.apple.com`, `aud` equals the audience, `exp`
in the future, `iat` at most 5 minutes in the future, and the `nonce` claim when the
caller gives a nonce. Standard library only.

Key fetches are bounded: at most one fetch of the key set runs at a time, callers that
need it share its result and honour their context, cached keys stay readable during a
fetch, and after any fetch (success or failure) the next one may start no sooner than 60
seconds later. An unknown `kid` inside that window fails at once. Unknown ids are never
cached.

An account is found by `apple_sub` only, never by email. A sign-in with an unknown
`apple_sub` creates a new account. It never attaches to an existing account. The owner's
existing data is bound to his Apple identity by an explicit admin step
(`BindAppleSub(accountID, sub)`), which fails when the account or the sub is already bound.

Account deletion and Apple: the delete request carries a fresh `authorization_code` from a
new Sign in with Apple. `AppleClient.Revoke(ctx, code)` exchanges it at
`https://appleid.apple.com/auth/token` and revokes the returned refresh token at
`https://appleid.apple.com/auth/revoke`. The client secret is a JWT signed with ES256 from
the team id, the key id and the private key of the config (crypto/ecdsa, standard library).
A failed revocation never blocks the deletion: it stays in `apple_revocations`. No Apple
refresh token is stored. The exchange returns an identity token; the client verifies it
and compares its subject with the `apple_sub` of the account that is deleted. On a
mismatch nothing is revoked and the obligation stays open.

## C4. Buttons, workouts, weight

Per-account store (internal/fuel/sqlstore, one migration, schema 7). The migration is
gated: `Open` applies it only when the caller asks for the consumer schema (an option of
`Open`, off by default). With the option off a schema 6 store stays at 6, so the previous
fueld binary can still open it. With the option off the accessors of this section return
one error value. A store that is already at 7 opens with or without the option.
cmd/fuel-store reads stores of schema 6 and 7 and never migrates.

- `buttons(key TEXT PRIMARY KEY, pin_rank INTEGER, hidden INTEGER NOT NULL DEFAULT 0, label
  TEXT, scale REAL, updated_at TEXT)`. `key` is the recent key of an item (recent.go) or
  `workout:<id>` for a workout button.
- `workout_buttons(id TEXT PRIMARY KEY, label TEXT, kcal REAL, minutes INTEGER, created_at,
  deleted_at)`.
- `workouts(id TEXT PRIMARY KEY, record_date TEXT, label TEXT, kcal REAL, minutes INTEGER,
  source TEXT, source_id TEXT, button_id TEXT, created_at TEXT, deleted_at TEXT)`; `source`
  is `button`, `api` or `import`. `UNIQUE(source, source_id)` where `source_id` is not
  null: a second write with the same pair updates the row and never adds one (a repeated
  import counts once).
- `weights(id TEXT PRIMARY KEY, record_date TEXT, kg REAL, source TEXT, source_id TEXT,
  created_at TEXT, deleted_at TEXT)` with the same unique rule.
- A delete sets `deleted_at`. Sums and "newest weight" ignore deleted rows.

Ranking, a pure function `RankButtons(uses, prefs, now, limit)`:

- A use is one logged item with its recent key and time. Variants of one food share a
  slot by the family rule that /fuel/frequent has today.
- Score of a slot: the sum over its uses of the last 60 days of `0.5 ^ (age_days / 21)`.
- Order: pinned slots by `pin_rank`, then the rest by score, then by the newest use.
  Hidden slots are left out. A pinned slot with no use in 60 days stays.
- A slot shows the portion of its newest use, times `scale` when the preference has one.
- `label` changes only what the button shows. It never renames logged items.
- This ranking is new code next to /fuel/recent and /fuel/frequent. Those two routes and
  their results do not change.

## C5. Model providers and the single call

- `whisper_key`: the key for speech transcription (OpenAI). Empty means `model_key`, and
  that fallback is allowed only when `model_provider` is `openai` and `model_base_url` is
  empty. With any other provider or base URL an empty `whisper_key` turns voice off (a
  voice message gets a clear error) and the model key never goes to OpenAI.
- `model_base_url`: an OpenAI-compatible base URL for the existing adapter (empty means
  OpenAI). Google's endpoint `https://generativelanguage.googleapis.com/v1beta/openai`
  accepts the schema and the photos (eval of 2026-11-25).
- `model_provider = "codex"`: one `codex exec` process per call on a ChatGPT login in
  `codex_home`, with `--ignore-user-config --ignore-rules --ephemeral --skip-git-repo-check
  -s read-only`, an empty temporary working directory, every built-in tool disabled, web
  search off, `--output-schema` with the output schema, `-o` for the answer, one `--image`
  per photo, the model and the effort of the config. The adapter fails closed: a non-zero
  exit, a missing output file or JSON that is not an object is an error. The prompt goes
  through stdin and the argument list ends with `--` and `-`.
- The codex provider is EXPERIMENTAL. It is refused at startup unless
  `codex_experimental = true`, and it is refused for a codex version that is not in the
  list of versions for which the tool inventory test passed. That test (build tag
  `integration`, run outside the sandbox) points the binary at a local fake provider and
  asserts that the request carries no tool at all.
- A plan ("what do I get if I eat X") logs nothing. Its reply states the kcal and the
  protein of the planned items, and the numbers come from code, not from model text. The
  next "ate it" logs exactly the planned items.
- A log with photos logs every food that any photo shows, also a food that is only in the
  background of another photo of the same message.
- No prompt names a person. The model gets the goals of the account as data.
