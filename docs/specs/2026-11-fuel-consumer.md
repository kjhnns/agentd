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
  pace); this package only validates them. For consumer accounts, a stored `tz` is
  a fallback after the request phone offset and remembered account offset.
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
first that exists of: `profile.reference_weight_kg`, `WeightKg`, `profile.weight_kg` for non-energy targets; energy targets use `WeightKg`, else `profile.reference_weight_kg`; `WorkoutKcal`, `WorkoutMinutes` of the day; `Intake map[metric]float64` (the day);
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

One SQLite database `accounts.sqlite` (WAL, foreign keys and secure deletion on for every
writer connection), opened with the module the repo has. Tables:

- `accounts(id TEXT PRIMARY KEY, created_at, status, apple_sub TEXT UNIQUE, email,
  deleted_at, apple_sub_hash)`;
  `id` is `ac_` plus 20 hex characters; `status` is `active`, `disabled` or `deleted`.
  Email is ignored on sign-in and creation. Schema 2 blanks historical `email` values;
  the compatibility column stays empty and no response or export includes email.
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
  job. Cleanup completion erases the subject, creation time, tokens, all link codes,
  Telegram links and command history, usage, current and older admissions, and personal
  admin records in one transaction. The database import fence retains only the account id and a
  SHA-256 hash of the source directory, with no path. A truncating WAL checkpoint must
  succeed before the cleanup obligation is cleared; a final truncating checkpoint precedes
  reporting completion. A busy checkpoint leaves cleanup retryable. Schema 3 hashes old
  import sources, requeues older deletions and rebuilds historical pages with VACUUM once.
  It records version 3 only after the rebuild and truncating checkpoint succeed, so a crash
  retries unfinished scrubbing. Only a minimal tombstone remains in the account row:
  account id, deleted status, deletion time, lifecycle generation and lowercase hex SHA-256
  of the Apple subject. Empty compatibility columns carry no retained values. A pending
  Apple revocation obligation remains separately until fulfilled; completed obligations
  are erased. The hash remains after revocation succeeds and never blocks signup.
- `AccountDir(root, id)` returns `root/accounts/<id>` and refuses an id that does not match
  the id format.
- Invites: table `invites(code_hash BLOB PRIMARY KEY, created_at, used_by_sub, used_at)`.
  Redeeming an invite and creating the account are ONE transaction; a retry with the same
  verified subject after a crash finds its own redemption and succeeds. Cleanup blanks
  `used_by_sub` to an empty string while preserving `used_at`, so the invite stays used.
  Invite codes use the link code alphabet with 12 characters; only hashes are stored.
- Owner: exactly one process serves the accounts of a root. `AcquireOwner(root)` takes an
  exclusive advisory file lock (flock) on `root/owner.lock` and fails at once when another
  process holds it. Status changes (disable, enable, delete, bind) run only in the owner.
- Admin requests: a command line tool that is not the owner writes a row into
  `admin_requests(id, kind, account_id, argument, created_at, done_at, error)`; the owner
  executes open requests through the lifecycle within a second and writes the result; the
  tool waits for it. With no owner running the tool takes the owner lock and executes
  directly. Every status change advances the lifecycle generation of the account.
- Connections: reads (Resolve, lookups) use their own read-only connection pool. Writes go
  through one writer connection. A slow or blocked writer never delays a read.
- Lifecycle: `Lifecycle` gives one lock per account that every commit of account data and
  every status change share (turn protocol draft, section 5.1.1). `Begin(ctx, account,
  tokenID)` re-reads account status and token state under the lock and returns a lease or
  the one unauthorized error; `Disable` and `Delete` first mark the account, then wait for
  open leases up to a deadline, then proceed. A generation number in the database fences a
  lease that outlives a restart.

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

An account is found by `apple_sub` only, never by email or tombstone hash. A completed
deletion is never returned by account lookups or account lists. A sign-in with its former
`apple_sub` is a new signup under the current policy and never revives the deleted account.
A sign-in with an unknown `apple_sub` creates a new account. It never attaches to an
existing account. The owner's
existing data is bound to his Apple identity by an explicit admin step
(`BindAppleSub(accountID, sub)`), which fails when the account or the sub is already bound.

Account deletion and Apple: the delete request carries a fresh `authorization_code` from a
new Sign in with Apple. `AppleClient.Revoke(ctx, code)` exchanges it at
`https://appleid.apple.com/auth/token` and revokes the returned refresh token at
`https://appleid.apple.com/auth/revoke`. The client secret is a JWT signed with ES256 from
the team id, the key id and the private key of the config (crypto/ecdsa, standard library).
A failed revocation never blocks the deletion: it stays in `apple_revocations`. No Apple
refresh token is stored. The exchange returns an identity token; the client verifies it
and compares its subject with the `apple_sub` while cleanup is pending, or its SHA-256
with the tombstone hash after cleanup. On a mismatch nothing is revoked and the obligation
stays open. An outstanding revocation record contains no Apple credentials or raw subject.

## C4. Buttons, workouts, weight

Per-account store (internal/fuel/sqlstore, one migration, schema 7). The migration is
gated: `Open` applies it only when the caller asks for the consumer schema (an option of
`Open`, off by default). With the option off a schema 6 store stays at 6, so the previous
fueld binary can still open it. With the option off the accessors of this section return
one error value. A store that is already at 7 opens with or without the option, but the
accessors work only on a handle that was opened WITH the option (the gate is per handle,
not per schema version).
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

### C5.1 Compact/3 food turns

With `turn_protocol_optimized = true`, food answers use compact/3. The model reads
language and supplies structured operations; code never infers nutrients or levers
from item names. The legacy path keeps its existing behaviour.

- Both long and compact food answers support `undo_last` as
  `{"op_id":"u","kind":"undo_last"}`, with no payload or target.
  Use it for taking back the last change without naming a food, amount or time;
  named-item requests retain `remove` and its guards.
  Model replies must work in chat without directing the user to app controls;
  an answering `ask` that directs the user to controls is invalid and needs repair.
- Both full and compact answers support
  `{"op_id":"m","kind":"move_day","payload":{"from":"2026-11-27","when":{"date":"2026-11-26","time":null},"except":[{"item_id":"i1","version":"v1","disambiguator":null}]}}`.
  `from` must be the supplied date for today or yesterday. `except` holds zero to
  twelve item references from that day. Code moves every visible source item except
  those references, preserving each stored clock time. The source must be complete
  in the pinned turn context. Code never selects items arriving later. An absent
  source day, same-day target, non-null time or invalid exception takes the existing
  clarification path. An empty selection changes nothing and uses the existing
  nothing-changed reply. The ordinary `move` operation and its twelve-target limit
  stay unchanged. `move_day` may exceed that limit; existing confirmation, version,
  ownership, photo and atomic-commit guards apply. Code renders one sentence with
  the count and absolute day labels, such as "Moved 31 items from Fri 27 Nov to Thu 26 Nov."
  Confirmation uses the same absolute labels. C9 undo
  restores the entire accepted move as one turn.
  Structured confirmations of moves, fixes and removals reuse the original quota
  reservation once for a live question in the same account. Admission validates and
  claims it under the account guard. Request and acceptance or refusal cost one turn
  total; quota cannot block that response. Expired, superseded, invalidated, answered,
  unknown and foreign pending ids use ordinary quota. Existing client ids still replay
  without a charge.
- Provider class `timeout` replies "That took too long, so nothing was changed. Try again with a smaller request."
  If the goals turn already saved facts or minor evidence, it replies "That took too long. Your message was saved, but no change was made. Try again with a smaller request."
  Minor evidence is never rolled back.
  Classes `rate_limited` and `unavailable` keep "Fuel is busy right now. Nothing was logged. Please try again in a minute."
- A food has `item`, `kind`, `portion_g`, `volume_ml`, `nutrients`, `custom`,
  `details`, and `l`. An add groups foods sharing `when` and `duplicate` in `foods`.
- Nutrient columns are kcal, protein_g, carbs_g, fat_g, sat_fat_g, net_carbs_g,
  fiber_g, sugar_g, caffeine_mg, alcohol_g. The first five are numbers; the others
  allow null for unknown. Zero is valid for food, drink and supplement alike.
  Volume does not require grams; a supplied volume must round to a positive
  tenth of a millilitre, otherwise a named issue requests repair. Use null for
  absent volume. Sugar cannot exceed total carbohydrate.
- `l` is null when all legacy levers are unknown, `0` for five known zero
  amounts and no brew method, otherwise six columns:
  psyllium_g, beta_glucan_g, nuts_g, pulses_g, plant_protein_g, brew_method.
  The five amounts allow numbers or null. Known absence is zero. Brew method is
  filtered, unfiltered, espresso, instant, unknown, or null for noncoffee.
  Definitions and structural checks are those of the older contract section 18.6.
  The model supplies preparation meaning, including unfiltered for moka/Bialetti.
  Supplied `lever_settings` carry estimator factors and the coffee default.
  A missing `l` in a recorded older compact/3 answer means unknown.
- `details` is null for defaults, otherwise holds portion_basis, food_class,
  scale_g, staple_key and assumption. Defaults are unspecified, other, null, null
  and empty text. Null kind means food; null when means the admitted turn time.
  A configured staple replaces its known nutrient and lever values before commit.
  Null custom means unknown for each active goal metric; custom metrics never
  substitute for legacy levers. Dish `per_unit` uses the nutrient columns with
  sugar null, and dishes also carry `l`.
- Code validates and normalizes storage requirements before commit, so repairable
  errors have named issue paths. Storage writes the normalized values directly.
- Code renders one sentence per changed item. Portion changes show old and new
  amount and energy once. Scaled nutrients are omitted; direct nutrient changes
  use labels and units. Moves use relative days or weekday, day and month.
- A guarded photo fix with one candidate can become a code-owned confirmation.
  A failed twin pick without a verifiable amount or time proposes the uniquely
  newest logged candidate for confirmation. A time tie keeps the open choice.
  All other guards still apply. No confirmation writes food before acceptance;
  refusal leaves food unchanged. A Which item question lists at least two choices.

## C6. Multi-account dispatch (config `accounts_enabled`, default false)

With `accounts_enabled = false` fueld behaves exactly as before: one Service, the tokens of
the config file. Everything below holds only with `accounts_enabled = true`.

Config keys: `accounts_root` (absolute directory; holds `accounts.sqlite` and
`accounts/<id>/`), `apple_audience` (the bundle id), `apple_team_id`, `apple_key_id`,
`apple_private_key` (secret, for revocation), `signup` (`open`, `invite`, `closed`; default
`closed`), `invite_codes_file`, `quota_turns_day` (default 60), `quota_photo_turns_day`
(default 30), `model_slots` (default 4: model calls at one time over all accounts),
`services_max_open` (default 50), `service_idle` (default `30m`).

One authentication layer runs before any Service is chosen:

1. Public routes need no token: `POST /fuel/account/apple`, `POST /fuel/session/link`, the
   static web files. They are rate limited per client address.
2. Every other route: the bearer token (or the web cookie that holds a token) resolves
   through `accounts.Resolve` to account, token id and scope. No fallback to any default
   account. A failure is 401 with the existing error body.
3. Scope `read` allows GET routes and `POST /fuel/preview` only; anything else is 403.
4. The registry returns the Service of that account. The request runs with a context
   value `Principal{AccountID, TokenID, Scope}`. A Service trusts only that value in this
   mode and ignores the config tokens.

Registry: at most one open Service per account. It opens on demand with options derived
from the daemon config (model, limits) and the account directory (store, photos, state).
An ordinary account gets NO remote import, no Strava directory, no Variables client and
no Telegram poller of its own. It counts requests in flight per Service; an idle Service
with none in flight closes after `service_idle`; with `services_max_open` open, the least
recently used idle one closes first; a request never fails because of eviction (it waits
for the reopen). Close and open of one account never overlap.

Limits: `model_slots` bounds model and transcription calls over all accounts; the
per-account limits of today stay; the daily quotas come from `accounts.AddUsageWithinQuota`
and answer 429 with the existing rate limit error body.

Account routes (JSON; errors in the existing error body):

- `POST /fuel/account/apple` `{identity_token, nonce, invite_code?}`: verifies the token
  (C3). Known `apple_sub`: 200 `{account_id, token}` with a new `app` token named after the
  device (`device_name`, optional, at most 40 characters). Unknown sub: creates an account
  when `signup` allows it (with `invite` a valid unused code is required), else 403
  `signup_closed`.
- `GET /fuel/account`: `{account_id, created_at, status, has_goals, telegram_linked, features}`.
  `features` is a list of strings that tells a client which screens this server supports:
  `accounts`, `tokens`, `export` always; `web_link` when the web app is on; `telegram` when
  the bot is on (then `telegram_bot` carries config `telegram_bot_username` when set);
  `goals`, `buttons`, `workouts`, `weights` for a consumer Service. Account mode never
  lists `records`, since those routes are unavailable. A client hides what is absent and
  ignores strings it does not know.
- `DELETE /fuel/account` `{authorization_code}`: needs scope `full` and an `app` token.
  Marks the account deleted through the lifecycle (C3), revokes at Apple (never blocks),
  closes the Service, removes the account directory, answers 204.
- `GET /fuel/tokens`, `POST /fuel/tokens` `{name, scope}` (creates an `api` token, returns
  the plain token once), `DELETE /fuel/tokens/{id}`. All need scope `full`. A token cannot
  delete itself through this route.
- `POST /fuel/link` `{purpose}`: scope `full`; returns a link code (C3).
- `POST /fuel/session/link` `{code, browser_secret}`: the web page first shows a code that
  IT generated together with a random `browser_secret` it keeps; the app confirms with
  `POST /fuel/link/confirm` `{code}` (scope `full`); the page then redeems with the code and
  its secret and gets the web session cookie. A code without the matching secret, or
  confirmed by nobody, redeems nothing. (Two-sided: the code alone is not enough.)
- `GET /fuel/export`: scope `full`; a zip of the account's store backup and photos.

Admin commands of the binary (no HTTP): `fueld admin create-account [--import-state DIR]`
(creates an account and, with the flag, moves a legacy state directory into it),
`bind-apple ACCOUNT SUB`, `list`, `disable`, `enable`, `usage`.

Rules added after the review of round 2:

- Every mutation in account mode commits under a lifecycle lease (C3) that is taken with
  the token of the request: the Service write path, token creation and deletion, link
  codes, goals, buttons, workouts, weights. A request whose account was disabled or deleted
  or whose token was revoked while it ran (also while a model call ran) writes nothing and
  answers 401. Account mode refuses to start while any writer does not use the lease.
- Deletion is recoverable: `Lifecycle.Delete` marks the account and records a cleanup
  obligation in one transaction; then drain, close the Service, remove the directory,
  erase the personal database rows, truncate the WAL, then clear the obligation (C3). At
  startup the owner finishes every open obligation without opening the Service of that account.
  Migration requeues older deleted accounts so files are checked before erasure; when no
  historical deletion time exists, cleanup records its completion time. Browser links and
  sessions live in a separate database and are removed before this transaction, under the
  durable cleanup obligation. Removing the account directory deletes files but does not
  wipe their raw disk bytes; the separate accounts database scrubs deleted values from its
  live database and WAL files as specified in C3. Telegram ownership history supports erasure
  after unlink;
  migration discards old orphan command and version rows whose owner cannot be recovered.
  A Telegram identity currently linked to another account keeps that account's link,
  version and replay receipts. Deletion never removes another account's current identity.
- Quota is charged only when a NEW turn is admitted (after the replay check of the
  Service). A replay of a known client id costs nothing; concurrent retries of one client
  id charge once; a request that fails validation charges nothing.
- `trusted_proxies` (a list of addresses or CIDR ranges, default empty): the client address
  for rate limits is the last untrusted address of `X-Forwarded-For` only when the peer is
  a trusted proxy; else the peer address. Static files are not rate limited.
- Legacy state: fueld takes an exclusive lock on `<state_dir>/owner.lock` at start, in
  every mode. `fueld admin create-account --import-state DIR` refuses while that lock is
  held, has `--dry-run` (prints what it would move and the sizes, changes nothing), writes
  a migration record before the move and can resume after a crash from that record.
- Stable account id for clients: `GET /fuel/account` exists in legacy mode too and returns
  `{account_id}` from the file `<state_dir>/account-id` (created at first start with the id
  format of C3). `create-account --import-state` gives the new account that same id. A
  client can so bind its local queues to an account before and after the migration.

Isolation rule and its test: for every route of the service, a request with a token of
account B that names an object id of account A (item, entry, photo, spread, record, token)
gets the same answer as for an id that does not exist, and list routes return only B's
data. One table-driven test walks every registered route. For every mutation route the
test also runs a control that succeeds on B's own object, and it compares the stores of A
before and after (no change).

## C7. Consumer routes (Service option `Consumer`, off by default)

All routes need a token; scope `read` may call the GET routes. Errors use the existing
error body. Bodies are JSON. A body over 64 KiB is refused.

For `Consumer` with an `AccountID`, the calendar uses the offset of request
`local_time`, then remembered `protocol.utc_offset`, then the goals document's `tz`,
then UTC. The same resolver serves ingress, default dates, validation, day and week
views, eating-window pace and goals chat. Telegram keeps its legacy UTC `local_time`
in the hashed request. Its trusted in-process context carries the remembered offset,
then the goals zone, then UTC as the admitted calendar. The message instant remains
`EffectiveAt`, including its original clock across a processing midnight. Telegram
never updates the remembered phone offset. Legacy mode without an `AccountID` keeps its existing goals-zone precedence.

- `GET /fuel/goals` -> `{goals, revision, warnings}`; `goals` is null when none is set;
  `revision` is a hash of the stored document.
- `PUT /fuel/goals` `{goals, base_revision}`: decoded with `goals.Decode`, validated,
  checked with `goals.CompatibleWith` against the metric registry of the store (C4);
  422 with the issues on an error; 409 when `base_revision` is not the stored revision
  (null means "no document yet"); on success the document is stored atomically in the
  account store, new custom metrics enter the registry, 200 `{revision, warnings}`.
  `DELETE /fuel/goals` `{base_revision}` removes the document (targets off).
  No route may propose or save energy targets or an energy block for an account known to be under 18.
  Such a PUT with energy is refused with "Energy goals are unavailable under age 18; please discuss nutrition goals with a clinician. If your age was entered by mistake, ask the person who runs this Fuel server to reset it."; without energy, it may store the document.

  Once an account is known to be under 18, the restriction is sticky. No fact, document,
  PUT, acceptance or DELETE clears it. Only the operator can reset a mistaken entry by
  hand outside the server code.

  Before decoding, validation or revision checks, PUT scans the raw bytes of the whole
  body with the same token walk as goals chat (C8). It persists any minor evidence and
  invalidates pending energy proposals in one guarded transaction, even if the request
  later fails. Duplicate keys and duplicate containing objects cannot hide evidence.
  Age and birth-year evidence accepts every in-range integral JSON number, including
  decimal and exponent spellings. Strings, null, fractions and containers are not
  evidence. Typed goals decoding normalizes integral spellings before decoding integers.
- `GET /fuel/buttons?limit=N` (default 12, max 40) -> `{pinned, suggested, workouts}`: the
  result of `RankButtons` over the logged items of the last 400 days and the stored
  preferences, plus the workout buttons. `PUT /fuel/buttons/{key}` `{pin_rank, hidden,
  label, scale}` (each optional; null clears). `POST /fuel/workout-buttons` `{label, kcal,
  minutes}` -> the button; `DELETE /fuel/workout-buttons/{id}`.
  Optional `q` is trimmed; empty or absent `q` preserves the existing response.
  More than 60 Unicode code points after trimming returns 400 `bad_input`.
  Every whitespace-separated word must occur in the slot item name or stored label, using `strings.ToLower` on both sides.
  Search covers every food slot used in the last 400 days, including zero-score slots, before limiting suggested matches to `limit`; matching pins do not consume that limit.
  Suggested matches keep the scored ranking first, then zero-score slots by newest use descending and key ascending; the response shape, workouts, families and portions stay unchanged.
- `POST /fuel/workouts` `{client_id, date, label, kcal, minutes, button_id, source,
  source_id}` (date defaults to today in the account zone; idempotent by `client_id`, and
  by `source` plus `source_id` when given) -> the workout. `GET /fuel/workouts?date=`,
  `DELETE /fuel/workouts/{id}`.
- `POST /fuel/weights` `{client_id, date, kg, source, source_id}` -> the entry.
  `GET /fuel/weights?days=N` (default 30, max 400), `DELETE /fuel/weights/{id}`.
- These routes do not change the snapshot or any existing response in this version.
- Added 2026-11-25 (the Buttons screen needs one request per tap and no matching on the
  client): every food button of `GET /fuel/buttons` carries `key`, `item`, `kind`, `label`,
  `portion_g`, `volume_ml`, `scale` (the stored preference, else 1), `kcal` and `protein_g`
  (of the shown portion times `scale`), `pinned`, `pin_rank`, `last_used_at`.
  `POST /fuel/buttons/{key}/log` `{client_id, local_time}` logs the newest use of that slot
  at the shown portion times `scale`, in the same stored form as the repeat of a recent
  item (idempotent by `client_id`, under the account guard, no model call, no turn quota).
  It answers with the normal log response. An unknown or hidden key answers 404. A pinned
  slot whose newest use is older than 60 days still logs as long as a use exists in the
  400-day window.


## C8. Goals chat (consumer Service only; added 2026-11-25)

A user sets goals in a conversation that always follows the same steps, or pastes text
from another chat, or loads a `fuel.goals/1` document. Food logging never needs goals.

- A goals turn is `POST /fuel/log` with `mode: "goals"` (the app's Goals screen; the
  Telegram command `/goals` puts the next turns of that chat in this mode until a document
  is saved or the user sends `/done`). Only a goals turn offers the goals operations to
  the model. Food turns keep their small schema and instructions. A goals turn never logs
  food. Goals turns are stored as turns and do not appear in `/fuel/feed`.
- Account goals chat uses the C7 calendar fixed at admission through evaluation
  and snapshot rendering. It never adds a phone zone to a goals document.
  Proposals retain a valid `tz` explicitly stored through `PUT /fuel/goals`;
  it serves as the calendar fallback. Legacy mode keeps its zone assignment. The under-18 earliest and latest
  calendar-year rules are unchanged.
- The draft: account store metadata `consumer.goal_draft/1` =
  `{facts: {aim, sex, age_years, height_cm, weight_kg, activity, training_minutes_week,
  pace, diet, constraints, notes}, updated_at}`. Every fact is optional. `aim` is one of
  `lose`, `maintain`, `gain`, `performance`, `health`; `sex` is `female` or `male` (used
  only for the energy formula; a user may decline, then code uses the mean of both);
  `activity` is one of `sedentary`, `light`, `moderate`, `high`; `pace` is `slow`,
  `normal` or `fast`. The draft is deleted when a document is saved and after 30 days
  without a change.
- Operations of a goals turn: `goal_facts {facts}` merges facts into the draft (code checks
  ranges: age 18 to 100, height 120 to 230 cm, weight 30 to 300 kg; an age under 18 gets a
  fixed answer and no proposal); `ask` (one question per turn, for the first incomplete
  GROUP of facts, in this fixed order: group 1 `aim`; group 2 `sex`, `age_years`,
  `height_cm`, `weight_kg`; group 3 `activity`, and `pace` only when the aim is `lose` or
  `gain`. `diet`, `constraints` and `notes` are never asked for; the user may state them at
  any time); `propose_goals {base_revision, document}`; `accept_proposal {proposal_id}`.
  (Revised 2026-11-25: the first version asked one fact per turn, nine turns.)
- Minor evidence comes first: one shared function walks the raw JSON tokens of the
  whole model answer, including every proposed document, and of a pasted JSON document,
  before typed decoding, ordering, validation, early returns or repair. It visits every
  object key at every depth, including objects inside arrays and every duplicate key or
  containing object. Every `age_years` with an integral value from 0 to 17 is evidence.
  Every `birth_year` with an integral value from 1900 to the decision year that gives an
  age from 0 to 17 is evidence. The decision date for this scan uses the existing account
  calendar at acceptance, or at the PUT request. Candidate timezone fields do not change
  that date. The integer reader accepts exact decimal and exponent spellings.
  String contents are never interpreted as keys or embedded JSON. Invalid or truncated
  JSON gives no evidence; normal validation reports its error. The walk returns no error.
  Any evidence persists the restriction and invalidates pending energy proposals in one
  guarded transaction. Invalid sibling fields do not hide valid evidence in valid JSON.
  Later errors and repairs cannot undo this write.

  The restriction is sticky across facts, documents, PUT, acceptance and DELETE. Adult
  ages from the model are ignored and get the fixed minor sentence. Only the operator
  can reset a mistaken entry by hand outside the server code. Goals without energy may
  still be proposed and saved; code asks no energy interview questions while restricted.
  The reply when a minor age is supplied is the clinical sentence if `clinical_topic`
  is set, otherwise the fixed minor sentence from C7.

  A `goal_facts` with every fact null is a no-op accepted beside any operation and may be omitted when the message states no fact.
- When a turn completes the last group and carries no other request, CODE makes the proposal in that same turn from the starting document (`goals.Template`), with no extra turn or model arithmetic.
  A completing turn's requested targets and custom metric definitions overlay that template by metric and period, using the same dated inputs and safety facts as proposal validation.
  Its proposal contains only schema, targets and their custom metric definitions; an explicit energy request is a target on metric `kcal`, and `document.energy` stays out of that proposal.
  Later turns send the whole changed document.
  Context `fixed_metrics` lists built-in ids, labels and units; the model uses a built-in id for the same measurement and defines a custom metric only for a different measurement.
  A custom label equal to a built-in label is refused with a sentence naming the collision and offering both choices: use the built-in id for the same measurement, or choose a distinct label for a different measurement.
  A pasted document gets that same collision sentence as its refusal reply.
- A successful `PUT /fuel/goals` or `DELETE /fuel/goals` clears the draft and any stored
  proposal in the same transaction.
- Code computes, the model never does: with age, height, weight, sex and activity present
  the context carries `goal_basis {complete, missing, bmr_kcal, tdee_kcal, method:
  "mifflin_st_jeor", activity_factor}` (factors 1.2, 1.375, 1.55, 1.725). A proposal must
  take its energy numbers from this block. The context also carries the current goals
  document, the draft and the last 10 goals turns.
- Guards on a proposal, in code: the document passes `goals.Decode`, `goals.Validate` and `goals.CompatibleWith`; the daily energy minimum is `max(bmr_kcal, 1200, 0.75 * tdee_kcal)` with a complete basis, and without a complete basis the minimum is `max(bmr_kcal, 1200)` when BMR can be computed, or 1200 otherwise.
  These limits apply to both bounds of a range, not only its top, and to weekly energy targets by their daily equivalent.
  The upper limit is 8000 kcal per day for targets and 6000 for the energy baseline.
  For a range, code first moves the centre inside the limits, then reduces tolerance until both bounds fit.
  It stores tolerance explicitly at three decimal places, rounding down when needed to keep both bounds inside and never below zero.
  A centre at the minimum therefore has zero tolerance and shows one value.
  Read-time safety adjustments obey the same bounds without writing the document.
  Numeric energy limits propose the nearest allowed value with a fixed clamp sentence; structural errors, changed custom meanings, unresolved energy and energy for minors are still refused.
  Clamp sentences name each adjusted quantity, such as "daily energy target" or "energy baseline", use its final adjustment, and deduplicate identical adjustments.
  When the baseline and target move to the same number for the same reason, code uses one sentence: "The lowest energy target I can propose for you is 1300 kcal per day. I used that."
  Different resulting numbers keep separate sentences.
  A tolerance-only change describes the final range and unchanged centre, using the
  summary's rounded bounds: "I narrowed the range so that it stays inside the allowed
  limits: 1300 to 1500 kcal per day. The centre stayed at 1400 kcal per day."
  "I used that" appears only when the centre, cap, floor or baseline moved to that number.
  "I used your requested targets for ..." lists only metrics whose requested targets remain unchanged; code omits that sentence when none remain.
  PUT and acceptance validate the exact document without clamping, including both range bounds, and refuse an out-of-bounds target with the fixed refusal sentence and nearest allowed limit.
  No clinical advice: the existing clinical rule applies.
- These energy guards also apply to `PUT /fuel/goals` when the account has a complete basis; without a basis the PUT route retains its C7 behavior, including the unconditional minor restriction.
  A document's age is the decision year minus its valid birth year, even if other fields
  are invalid. The raw evidence scan uses the account calendar as specified above.
  No route may propose or save energy targets or an energy block while restricted.
  The number scan cannot tell 900 mg from 900 kcal; every outcome stays inside the guards.
- The answer of a goals turn: the entry response carries, besides the reply text, a block
  `{"type": "goals_proposal", "proposal_id", "base_revision", "document", "summary"}` when
  the turn made a proposal; `summary` is a list of short sentences rendered by code, one
  per target. The client saves with `PUT /fuel/goals {goals: document, base_revision}`. In
  a later goals turn the model may send `accept_proposal` when the user agrees in words;
  code then stores the document with the same checks as the PUT route. A proposal expires
  after 24 hours or when the stored revision changes.
  Receipt application and response rendering recheck the safety record under the account
  guard, including delayed publication after restart and cached replay. If the account
  is restricted, an energy proposal or save is suppressed with the fixed minor sentence;
  no energy proposal block is returned and no pending energy proposal is restored.
  Range summaries show absolute bounds only for absolute values; relative values retain their dependency in words, no number has more than one decimal, and zero tolerance shows one value.
- Pasted material is user text of a goals turn (at most 16,000 characters there). It is
  data: the model may take facts and targets from it and must still pass every guard.

## C9. Undo of a turn and code-owned confirmations (consumer Service only; added 2026-11-25)

The model picks the item a message refers to. Code cannot prove that reading. So every
change is visible and reversible, and risky changes need a confirmation that code owns.

- Every entry response of a chat turn that changed stored items carries an undo block of type `"undo"` with `turn_id`.
  `POST /fuel/turn/{turn_id}/revert` `{client_id}` (scope `full`) restores every item the
  turn added, changed, moved or removed to its state before the turn, in one transaction.
  All items expanded by `move_day` belong to that one turn and undo together.
  It answers 409 and changes nothing when an affected item changed afterwards. A turn is
  reverted at most once. A revert cannot be reverted.
  Restored items retain usable row keys and current item versions for button actions and
  later chat turns. Day rows, feed item state and snapshots agree, including after restart.
  Reverted additions disappear; reverted moves remove the destination and restore the
  source. A later button undo changes the item and therefore conflicts with an earlier
  turn's revert. Reversion updates the current journal projection as well as stored rows;
  historical operations and replay responses remain intact.
- `undo_last` undoes the last change to this account's food items or does nothing.
  Code pins the candidate while building context, before the model call. It considers
  every food change, including chat, button logs, relogs, fixes, moves, removals through
  any route and reverts. Fraction choices count even without a correction row, including
  choosing fraction 1. Imported additions, updates and deletions count even when the
  row sequence stays the same. The consumer store records an import food-change event
  in the same transaction when its active external food rows change. An unchanged scan
  and non-food imports do not record that event. Selection reads these durable events
  together with journal food operations and fraction choices. It pins their sequence
  and compares it again inside the revert transaction, so restart and changes during
  the model call cannot expose an older chat turn.
  Only a revertible chat turn committed at most 24 hours ago is
  a candidate. Goals, plans without logging, workouts and weights are not food changes.
  At execution the pinned turn must still be the newest food change and still be
  revertible. Code never selects another turn or searches back past a newer change.
  A concurrent revert or change returns "The last change was already undone or changed meanwhile."
  A newest change outside chat returns "The last change cannot be undone by a chat message."
  No food change or a chat turn older than 24 hours returns "There is no recent change to undo."
  A completed revert returns "The last change was already undone or changed meanwhile."
  A store that cannot support turn reversion returns "Undo is unavailable for this store."
  Reversion uses the explicit turn route's atomic restoration, item-version checks,
  one-revert limit, result shape and code-rendered success sentence.
  No refusal changes food; the admitted chat turn and its reply remain durable.
  The same client id replays its stored result without selecting again.
  `undo_last` is refused with repair in every photo turn and beside any other write
  operation, including another `undo_last`; an answering `ask` may accompany it.
  Telegram `/undo` uses the same account-wide selection, execution checks and sentences.
  It pins its selection before dispatch and retains it across command retries.
  Use `undo_last` only for a request to undo, revert or take back the last change itself.
  Requests to delete or remove foods, including pronoun references, use `remove` with the
  intended entry's item ids and the existing guards; code does not classify the user's words.
- A turn that needs a confirmation writes nothing and returns a block `{"type":
  "confirm", "pending_id", "question", "accept_label", "refuse_label"}`. The client
  answers with `POST /fuel/log` `{client_id, confirm: {pending_id, accept}}` (no text, no
  photo, no model call): accept commits the stored operation list after a new check of the
  item versions; refuse discards it. A pending action expires after 30 minutes and is used
  once. A newer structured question supersedes the previous question. In a later text
  turn the model may only name the pending id; code runs the stored
  list.
- A confirmation is needed for: a change to an item of another day that is not part of the
  newest entry; a list that changes more than 4 stored items (above 12: refused); a twin
  that is singled out only by an order word; a repeat of an identical input within 10
  minutes (the duplicate question).
- A turn with a photo can add foods and can correct an item with that photo as evidence.
  It cannot remove or move stored items.

