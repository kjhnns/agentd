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
  a fallback after the request phone offset and remembered account offset on every
  consumer route (C7).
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
then UTC. This rule holds for every consumer route, including relog, items, move,
spread tap and apply, fix, undo, fraction, day, week, snapshot, recent, frequent,
workouts and weights. It governs default dates, today, day and week boundaries,
wall-clock times, eating windows and days-back limits. Routes without `local_time`
use the remembered offset, then the goals zone, then UTC. A move preserves each
item's wall-clock time in this calendar. A nonexistent destination time moves
forward by the DST gap; a repeated time takes its first occurrence. The calendar
freezes on its first use, after any route-local timestamp validation, and stays
fixed through response rendering. Resolution does not persist an offset. The existing
offset writer remembers an admitted phone offset once in the accepted write phase.
For consumer accounts with `TurnProtocolEnabled=false`, the legacy food handler for
`POST /fuel/log` uses the remembered offset, goals `tz`, then UTC, ignores the
request offset, and does not persist its calendar for response recovery.
Requests refused before admission leave the remembered offset unchanged. Stored
instants remain real instants; existing data is not migrated. The under-18 date rules and energy floor retain their own rules.
Telegram keeps its legacy UTC `local_time` in the hashed request. Its trusted
in-process context carries the remembered offset,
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

- Every current entry response of an unreverted chat turn that changed stored items carries an undo block of type `"undo"` with `turn_id`.
  The feed offers this block only while that turn has not been reverted, including after restart; later changes to affected items do not suppress the offer.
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


## C10. Unified chat (config `unified_chat_enabled`, default false)

1. Scope and precedence. C10 changes conversation, admission and publication only when
   the switch is on. C2 documents, C7 account calendars and authorization, C8 safety, C9 food selection, confirmation and undo remain authoritative except as stated here.
   Startup refuses the switch without `consumer_enabled`, `turn_protocol_enabled` and
   `turn_protocol_optimized`. Off preserves today's admission and response bytes. The additive readers in rule 25 remain enabled after rollback.
   On, every natural-language consumer account turn on POST /fuel/log and Telegram uses
   compact/4, including pasted JSON and legacy goals mode. No classifier, summarizer, separate goals assistant, provider fallback or interpretation retry is allowed.
   Advertise `unified_chat_v1` and `chat_goal_proposals_v1` in account `features` only on.
   Start text and photo effort at low. Keep the camera launch setting and composer chips. This contract authorizes no navigation reorganization beyond the lead's decision 7.

2. Wire conventions. New objects have exactly the fields specified here; reject unknown
   and duplicate keys. Every field is required unless explicitly called optional. Arrays are never null. Nullable fields use JSON null, not an empty string sentinel.
   Numbers are finite JSON numbers; integers accept exact integral decimal/exponent forms.
   Lengths count Unicode scalar values; reject invalid UTF-8 and unpaired surrogates. `ID` is a nonempty trimmed opaque string of at most 128 characters. `Revision` is
   a lowercase SHA-256 hex string of 64 characters; absent goals have null revision. `Time` is UTC RFC3339 with seconds and optional fractional seconds, ending in Z.
   `Date` is a valid YYYY-MM-DD. Operation ids match `[a-z][a-z0-9_]{0,63}` and are unique.
   Goal revisions retain C7's hash of exact stored document bytes. Other revisions hash
   the UTF-8 JSON value with recursively sorted keys, no insignificant whitespace, Unicode
   unescaped, finite numbers in shortest decimal notation and negative zero written as 0.
   Object key order is immaterial on the wire. Receipt replay preserves stored bytes. The files in `internal/fuel/turnproto/testdata/unified/` are normative examples.

3. Request negotiation. The single marker is `X-Fuel-Chat: unified_chat_v1` on a request.
   Do not infer it from a user agent, app build, mode, text or saved account preference.
   It selects the unified representation for GET /fuel/feed, GET /fuel/entry/{id}, POST /fuel/log and POST /fuel/turn/{turn_id}/revert. Return `Vary: X-Fuel-Chat`.
   Unknown or multiple marker values return 400 `bad_input`. The marker is not part of the idempotency hash and never selects the engine; rule 1 selects the engine.
   Without it, return the current response envelopes and projection, including for new turns.
   With it, POST and entry polling return one entry from rule 15, not LogResponse. Telegram uses the same stored resolved reply and code-owned cards, adapted to buttons.

4. POST /fuel/log keeps client_id, text, local_time, intent_hint, intent, mode, confirm,
   and multipart image/audio parts with their present limits and meanings. JSON remains text/control only, maximum 64 KiB; multipart remains 24 MiB, at most four images of
   6 MiB each and one audio part of 10 MiB/120 seconds. Text is at most 16,000 characters after trimming for every unified turn. The transcript cap remains 12,000 characters.
   `client_id` retains the existing UUID rule. New optional non-null fields require the
   marker and are decoded in a new `internal/fuel/consumer_unified.go` ingress wrapper, dispatched after account authentication/lease acquisition in account routing, before
   Service.Handler's legacy mux. Decode ordinary unified requests there too, to raise the
   text cap. Do not register a duplicate mux pattern or round-trip new fields through readLogInput. `internal/fuel/http.go` stays byte-identical to commit 5209298.
   A text turn may carry `proposal_id: ID`, context only, identifying an account proposal.
   A tap is JSON `{client_id, proposal_action:{proposal_id:ID, action:"accept"}}` only.
   It cannot contain text, local_time, media, mode, intent, confirm or proposal_id outside
   proposal_action. A text proposal_id cannot accompany confirm and requires nonempty text.
   Multipart supports proposal_id as one UTF-8 text part, not proposal_action; duplicate
   singleton parts are errors. Ownership failures use 404, including foreign proposal ids. Example tap and linked text bodies (header required):
   ```json
   {"client_id":"00000000-0000-4000-8000-000000000001","proposal_action":{"proposal_id":"gp_protein","action":"accept"}}
   ```
   ```json
   {"client_id":"00000000-0000-4000-8000-000000000002","text":"Keep my current calories.","local_time":"2026-11-27T12:00:00-03:00","proposal_id":"gp_protein"}
   ```
   Canonical request hashing includes both new fields and existing intent/time/media
   content identities; absence differs from presence. Same client_id and same hash replay; same client_id and different hash return 409 `conflict`, without a model call.

5. HTTP outcomes. Natural turns return 202 while processing, 200 for terminal entries,
   including a model refusal, confirmation request or failed generation. A failed entry
   has status failed; a pending confirmation has status done and outcome awaiting_confirmation.
   Before admission: 400 `bad_input` (shape), 400 `empty_input`, 401 `unauthorized`,
   403 `forbidden`, 404 `not_found`, 413 `too_large`, 415 `unsupported_media`, 429 `quota_exceeded` (account quota), or 503 `store_unavailable` (retryable).
   Existing rate limiter errors retain 429 `rate_limited`. Read-only credentials cannot admit turns. A proposal tap returns 200 and an entry with empty reply text on success, including
   a tap on an already accepted proposal. Expired/superseded/conflicted proposals return
   409 `proposal_unavailable`; safety refusal returns 422 `invalid`; neither calls a model. A linked text turn may discuss a terminal proposal but cannot accept it.
   Errors retain `{error:{code:string,message:string,retryable:boolean}}`; 422 also has `error.issues: [{path:string,code:string,message:string}]`. Example:
   ```json
   {"error":{"code":"proposal_unavailable","message":"This proposal is no longer available.","retryable":false}}
   ```
   A tap failure is recorded with its HTTP status and receipt for idempotent replay.
   Replays never reserve quota or reexecute effects. No response asserts a commit until durable.

6. Provider answer. Maximum 128 KiB, nesting depth 16, zero to 32 operations, at most
   twelve new foods after expansion. All properties of the selected operation variant
   are required. Empty operations is valid for a question, small talk or scope response. No legacy answer envelope or reply.parts is accepted as a compact/4 answer.
   ```json
   {"v":4,"context_id":"cx_question","clinical_topic":false,"operations":[],"reply":{"ok":"Yes. Your current energy target is {target.kcal.range} per day. Tell me what you would like to change.","fail":null,"restricted":null,"adjusted":null}}
   ```
   All four keys are present. ok is a trimmed nonempty string of at most 1,000 characters;
   fail, restricted and adjusted are always nullable, otherwise the same string shape. Instructions request fail with operations, restricted with goal_facts/propose_goals,
   adjusted with propose_goals. Null is never an error; an omitted key is a schema error.
   Validate non-null unused branches, then ignore them. Drop optional branches with ref_syntax, ref_unknown, ref_unavailable or numeric_literal: set null and record
   execution.issues under rule 22, without repair. Answer in the current message's language.
   Aim for one or two sentences, at most 60 visible words, or 100 for a substantive question; these are product quality gates, not grounds for a second model interpretation.

7. Existing operations keep compact/3 payloads, enums, numeric limits and defaults,
   including add, fix, remove, move, move_day, relog, save_dishes, plan, undo_last, ask, accept_pending and reject_pending. Only undo_last omits payload entirely.
   plan.label and save_dishes.title remain absent and code fills `Meal` internally. Food objects retain item, kind, portion_g, volume_ml, nutrients, details, l.
   Include custom in the strict schema and answer only when active custom metrics exist;
   otherwise omit custom and code fills {}. No other food key may be omitted in compact/4. Null kind fills food; null details fills
   portion_basis unspecified, food_class other, scale_g null, staple_key null, assumption
   empty. Non-null details has all five keys; individual nulls select those defaults. Null custom fills null for each active metric; zero values must be explicit.
   Non-null custom has exactly the active metric keys, each number or null, as compact/3.
   `l:null` fills unknown, `l:0` fills five known zeros and null brew_method; otherwise use
   the existing six-column array. Never turn unknown into zero. Configured staple values
   override known nutrient/lever fields as today. Relog and proportional fixes inherit stored values and carry no redundant food. Dish per_unit and l keep compact/3 rules.
   These shorthands are the per-item trimming for this round; no new sparse food variant.
   Null when uses admitted date/time; null duplicate has null question_id. Null fix evidence uses existing default and still has to pass the existing evidence guard.
   Nutrients remain ten columns in C5.1 order. Example, with no active custom metrics:
   ```json
   {"op_id":"log","kind":"add","payload":{"foods":[{"item":"Banana","kind":null,"portion_g":120,"volume_ml":null,"nutrients":[107,1.3,27.4,0.4,0.1,24.3,3.1,14.7,0,0],"details":null,"l":0}],"when":null,"duplicate":null}}
   ```
   ask keeps `{purpose,choices,missing}`; extend missing with aim, sex, age_years, height_cm, weight_kg, activity, training_minutes_week, pace, diet, constraints, notes.
   Maximum missing is 18 distinct values, choices remains 0..60, labels 1..80 characters. At most one ask; it may accompany goal_facts for a missing-fact clarification.
   No fixed interview order, automatic completing proposal, first_missing or missing_group.
   Never request a fact already supplied by the merged context. A normal goal question
   uses no operation. Example: `{"op_id":"ask","kind":"ask","payload":{"purpose":"clarify","choices":[],"missing":["activity"]}}`.
   No-image turns reject purpose no_food as `photo_required`; the model must never mention
   an image as supplied without one. This semantic instruction has no phrase filter. Test and Thanks! each get a short model line and no operations. A menu question may
   create a nonconsumable comparison plan, never food writes. Clinical flags retain existing
   write restrictions; code selects a model branch, not a clinical sentence template.

8. Goal facts. `{op_id,kind:"goal_facts",payload:{facts}}` occurs at most once and first.
   Facts has exactly eleven required nullable keys, all shown below. Null means leave unchanged, not clear.
   aim: lose|maintain|gain|performance|health; sex: male|female|"" (explicitly declined);
   age_years: integer 0..100; height_cm: number 120..230; weight_kg: number 30..300; activity: sedentary|light|moderate|high; training_minutes_week: integer 0..10080;
   pace: slow|normal|fast; diet, constraints, notes: strings 0..500. Empty free text clears
   that fact. All-null is a no-op. Sparse semantic patches use required null slots on wire.
   Example: `{"op_id":"facts","kind":"goal_facts","payload":{"facts":{"aim":"performance","sex":null,"age_years":null,"height_cm":null,"weight_kg":null,"activity":null,"training_minutes_week":null,"pace":null,"diet":null,"constraints":null,"notes":null}}}`.
   Merge current profile, retained dated safety facts, weight observations and draft using
   C8 precedence; never treat reference_weight_kg as a current weight for energy basis.
   Ask only for facts needed for requested energy calculation. A protein-only edit does not require age, sex, height, activity or a completed energy basis.

9. Goal proposals. Payload is exactly `{base_revision,source,set,remove,document}`.
   base_revision is Revision|null. source is current|template|document. set is 0..24 complete provider target objects; remove is 0..24 identities; document is nullable.
   Identity is `{metric:string,period:"day"|"week",workout_minutes_min:integer|null}`,
   threshold 1..600 when present and legal only for day. No duplicate or overlapping identities in set/remove. A remove of an absent target is invalid_operation.
   A provider target has all C2 target keys, including nullable period, tolerance, when,
   and value with all five required nullable keys abs, per_kg, energy_frac, per_1000kcal,
   of_energy. Exactly one value is non-null. Null period means day, null tolerance means
   C2's range default, null when is unconditional. C2 bounds and compatibility apply. source current requires an existing document and null document. Replace set targets
   in their existing positions; append new identities in set order, then remove identities.
   Preserve every unrelated field, including notes, profile, energy and metric definitions.
   source template requires null document; code calls Basis and Template after merging
   this turn's facts, then applies set/remove with the same rules. Insufficient basis refuses the operation; no automatic proposal merely because facts became complete.
   source document requires empty set/remove and the complete provider goals document from turnproto/goals.go's goalsProposalSchema (all optional C2 slots present as null).
   Normalize nullable provider documents to sparse fuel.goals/1 before hashing/storage. Only source document changes definitions or other non-target fields. The document is
   at most 64 KiB, 24 targets, 8 custom metrics. In proposal input only, absolute kcal and
   energy baseline may be 0..7,000,000 so code can clamp; final C2/C8 limits still apply. Example current patch (the fixture uses an actual stored-byte revision):
   ```json
   {"op_id":"proposal","kind":"propose_goals","payload":{"base_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","source":"current","set":[{"metric":"protein_g","kind":"floor","value":{"abs":150,"per_kg":null,"energy_frac":null,"per_1000kcal":null,"of_energy":null},"tolerance":null,"period":"day","when":null}],"remove":[],"document":null}}
   ```
   At most one propose_goals. Never propose and accept in one answer. accept_proposal is
   `{op_id,kind:"accept_proposal",payload:{proposal_id:ID}}`; it stands alone except ask
   purpose answer. It must name the one pending proposal supplied in context, not infer
   an id from words. Example: `{"op_id":"accept","kind":"accept_proposal","payload":{"proposal_id":"gp_protein"}}`.
   clear_goals is `{op_id,kind:"clear_goals",payload:{base_revision:Revision|null}}`, stands alone and always needs C9 confirmation, including when goals are absent.
   Example: `{"op_id":"clear","kind":"clear_goals","payload":{"base_revision":null}}`. There is no goal undo. undo_last and the undo block retain food-only C9 meaning.

10. Safety and atomicity. Run every C8 safety check on each goal-touching turn, including
    acceptance and clear. Scan every admitted text/transcript for pasted JSON, and every raw model answer, including repairs and food answers, before typed decoding or error
    returns. Retain duplicate-key and integral-number evidence semantics and calendar rules.
    The same model call extracts prose ages into goal_facts. No lexical age classifier.
    Sticky minor evidence and invalidation of pending energy proposals commit independently.
    All other operations, draft changes, adult basis updates, plans and goal metadata commit
    together with food and receipt, or none. No optional operation stripping or later goal
    application may bypass this atomicity. Persist domain effects in the account transaction.
    All C8 floors, clamps, weekly equivalence, range bounds, maxima, compatibility and clinical restrictions remain. Proposal construction clamps; acceptance and PUT validate
    the frozen document without clamping. Recheck authorization, versions, expiry, goals revision and safety under the account guard immediately before committing.
    For source current only, unchanged energy expressions copied from the pinned current document count as supplied provenance for the incomplete-basis check. Check their
    resolved bounds again; never demand their numbers in the new message. A changed energy
    expression still needs the C8 basis or an explicitly supplied number. This removes the
    build-60 protein-edit trap without weakening any safety bound or creating new energy.
    A restriction that aborts a mixed turn aborts its food too. Minor evidence alone does not prohibit an otherwise eligible food log or non-energy proposal.

11. Branch selection is mechanical. Structural validation runs before normal effects.
    Confirmation required: publish only confirm; store all reply branches with the pending
    operations, including ok. No model text or proposal card is visible yet. Under-18 energy refusal selects restricted; other refused/failed commits select fail.
    Null/dropped restricted uses goals.EnergySuspendedSentence; null/dropped fail uses
    `I could not make that change. Nothing was changed.` Both have origin interface,
    selected_key null and empty provenance. Successful energy adjustment selects adjusted
    if available, otherwise ok; outcome stays adjusted and the card discloses adjustments.
    All other success selects ok. No text matching selects branches. Transport/structural failure uses rule 14.
    On confirmation acceptance, commit the frozen list, recompute receipt sources and publish
    the stored ok with references resolved against that committed receipt. No generation. For a clamped proposal awaiting confirmation, ok must describe the final proposal;
    the adjustment rows still disclose the clamp. Refusal publishes no stored model text.
    A confirmation tap always costs zero; stale/unknown taps return 409 `confirmation_unavailable`
    without a quota charge. C9's off-switch handling of invalid ids stays unchanged. A card acceptance changes card state with interface labels only and no new model text.
    A verbal acceptance is a natural turn and publishes its own selected model branch.

12. References. Scan only the four reply branches and ask choice labels. Reject Unicode
    General_Category Nd, Nl and No outside a reference, exactly Go's unicode.IsNumber. Letters with numeric values, including CJK numerals in Lo, are allowed. Food names,
    dish titles, plan labels, assumptions and every goals-document string are DATA fields:
    keep compact/3 and C8 rules, allow digits, and never scan or expand references there. Examples: `Skyr 0.2%`, `7up`, `assumed 2 slices`. Structured fields are data too.
    Stored/input strings inserted by references may contain digits; never scan them again.
    A reference is `{name}` with name matching `[a-z][a-z0-9_]*(\.[a-z0-9_]+)+`, at most 160 ASCII characters. No nesting, escapes, literal braces, expressions or JSON paths.
    Unknown name is ref_unknown; a known but absent/forbidden source is ref_unavailable.
    A known source whose value is null is available and renders `?`, never zero. Validate all branch syntax and all referenced sources against their branch snapshot
    before commit. ok/adjusted use simulated success; fail/restricted use unchanged state.
    Proposal/change/new-item references are forbidden in fail/restricted. Do not publish
    simulated values until the equivalent source is in a durable committed receipt. Invalid ok requires repair; invalid optional branches are dropped under rule 6.
    Invalid ask labels are invalid_operation with the reference/numeric code as detail.
    Do not build word, phrase or sentence filters. Semantic claims and image relevance need product evaluation.

13. Complete reference catalogue for this round. `m` is one of kcal, protein_g, carbs_g,
    fat_g, sat_fat_g, net_carbs_g, fiber_g, sugar_g, caffeine_mg, alcohol_g, water_ml, or a retained `x_` metric with its immutable unit. No other metric or path is legal.
    Canonical target key `k` is `<metric>_<day|week>_<none|wN>` (N threshold, no leading zero).
    `target.<m>` aliases only the single applicable daily target selected by C2 on admission;
    canonical keys also identify inactive conditional and weekly targets without ambiguity.
    proposal means this answer's created proposal, else the context's pending proposal; a linked terminal proposal supplies context only, not proposal references.
    Existing items get aliases i1, i2, ... in date/eaten_at/item_id ascending order before
    truncation. New add foods get `<op_id>_<one-based-index>`; plan items get p_<op_id>_<index>.
    These aliases serve reply/ask-label references only, never references inside data fields.
    Alias collision is invalid_operation. Context exposes every alias-to-id/version binding.
    `op` means a supplied op_id; `p` means a plan op_id or server context plan alias.
    The table is closed. Its patterns expand only over keys actually supplied or produced.

    | Name pattern | Meaning and source state | Formatter | Unavailable when |
    | --- | --- | --- | --- |
    | target.<k>.<value|low|high|range> and target.<m>.<value|low|high|range> | Evaluated admission target, before turn | target | No target, alias ambiguous, suspended; unresolved is known null |
    | target.<k>.remaining and target.<m>.remaining | Admission target minus final period intake; receipt after, before on failure | quantity | Target missing/suspended; incomplete intake gives null |
    | today.total.<m>, yesterday.total.<m> | Complete receipt final day totals, local admission dates | quantity | Day read unavailable; any unknown contributor gives null |
    | week.total.<m> | Receipt final totals, local Monday through today inclusive | quantity | Any source day unavailable; any unknown contributor gives null |
    | item.<alias>.name | Pinned stored name or normalized new name; receipt final | text | Alias omitted, item absent/removed |
    | item.<alias>.amount | Effective portion, g first except drink prefers ml; receipt final | quantity | Item absent; both amounts absent gives null |
    | item.<alias>.<m> | Effective nutrient/custom value, water_ml reads volume_ml; receipt final | quantity | Alias omitted/removed; unknown nutrient gives null |
    | plan.<p>.<m> | Frozen plan/comparison totals; simulation then receipt plans | quantity | Plan omitted, absent or wrong account; unknown contributor gives null |
    | goal_basis.<bmr|tdee|floor> | Code basis after merged facts, simulation then receipt; unchanged basis on failure | quantity kcal | Restricted energy; incomplete bmr/tdee gives null, floor uses C8 fallback |
    | proposal.<k>.<value|low|high|range> | Final frozen proposed target, simulation then receipt binding | target | No proposal, target absent/suspended; unresolved gives null |
    | change.<op>.<before|after> | Single affected item's effective amount at each side; receipt changes | quantity | Multi-item/nonfood operation; absent side gives null |
    | change.<op>.count | Distinct food identities affected, including move_day expansion; receipt changes | integer | Operation has no food selection |
    | change.<op>.date | Single destination date (source for remove); receipt changes | date | No unique date |
    | profile.<age_years|height_cm|weight_kg|reference_weight_kg|training_minutes_week> | Effective facts after merge, simulation then receipt; pre-turn on failure | profile | Missing fact gives null; unsupported field is unknown name |
    | profile.<aim|sex|activity|pace|diet|constraints|notes> | Same effective fact source | text | Missing fact gives null |
    | input.q<N> | Nth quantity token of current text followed by transcript, before turn | input | N absent |

    Formatter version is `fuel.format/1`, language-neutral, decimal dot, no grouping.
    quantity: kcal rounds half away from zero to integer; g, mg, ml, kg, cm, count and servings round half away to one decimal, strip trailing .0. Append one space and
    unit symbol, except count/servings have no suffix. Custom nonzero magnitudes below one use two significant digits in plain decimal, never round them to zero.
    integer has no unit. profile age is integer alone; training is integer plus ` min`; height uses ` cm`, weight ` kg`. text inserts raw stored text, without recursion.
    date is ISO YYYY-MM-DD from the pinned local Date. Null and declined sex render `?`. target value/low/high are quantity alone. Range raw value is [low,high], renders
    `low-high unit` with ASCII hyphen-minus, no spaces around it; equal bounds use one
    value. Count/servings ranges omit unit. No formatter adds per day/per week. For floor/cap, low=high=value; remaining is centre minus consumed, signed, never clamped.
    Missing period quantities remain unknown, not partial sums; interface text stays English.
    input scans left to right for maximal signed Unicode decimal runs, optionally followed
    by dot/comma and decimal digits, then optional spaces and one unit from kcal, g, mg, ml, kg, cm, min, minutes, h, hours, %, years (longest whole unit, case insensitive).
    No exponent/grouping interpretation: each matched numeric run is separate. No word quantities or Unicode nondecimal numerals are extracted. N starts at one, includes
    repeated occurrences, and is assigned before context truncation. Store literal span, scalar offsets, source text|transcript, parsed number and unit (empty if absent).
    Input references repeat the exact token, including its original digits, spacing and unit; they do not assert nutritional truth. Example context token:
    `{"name":"input.q1","source":"text","start":17,"end":22,"text":"150 g","value":150,"unit":"g"}`
    Every rendered reference, including text and unknown, gets provenance. Shape:
    `{start:integer,end:integer,reference:string,raw_value:number|string|null|[number,number],unit:string,formatter_version:"fuel.format/1",source_revision:Revision}`.
    Offsets are zero-based Unicode scalar indices, end exclusive, into reply.text, not UTF-8 bytes, UTF-16 units or grapheme clusters. Spans are ordered and nonoverlapping.
    Target source_revision is the pinned goals revision; other sources hash their frozen source object; input raw_value is the exact token string, with its request revision.
    Only ask choice labels also store spans in receipt.display_fields. For the model text
    `Here is the protein change to {proposal.protein_g_day_none.value} per day.`, the result is `Here is the protein change to 150 g per day.`:
    `{"start":30,"end":35,"reference":"proposal.protein_g_day_none.value","raw_value":150,"unit":"g","formatter_version":"fuel.format/1","source_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`. The fixtures pin the real source revision.

14. Repair and time. At most two reasoning transport starts; repair only an answer schema
    error, an invalid ok (ref_syntax/ref_unknown/ref_unavailable/numeric_literal), photo_required or invalid_operation. Optional-branch drops never start repair.
    Invalid operation includes inherited decoder/validator faults and invalid ask labels;
    retain their original code as detail. Revision races, safety refusal, unavailable evidence requiring clarification, transport errors and interpretation differences
    never trigger repair. The raw-evidence scan runs even on an invalid/failed answer. Repair context contains `{issues:[{code,field,detail}]}`, JSON Pointer field paths,
    nullable detail; never the validator's explanatory sentence. Example: `{"issues":[{"code":"numeric_literal","field":"/reply/ok","detail":null}]}`.
    Current defaults are log_budget 90s, model_timeout 60s, Codex 45s text/75s photo unless codex_call_timeout overrides. For unified turns, cap the whole job at 90s
    from completed body read (Telegram job start), or shorter configured log_budget, including queue, context and ASR. Effective call allowance C is min(model_timeout, 45s text or 60s photo,
    codex_call_timeout when explicitly configured). Reserve 5s for validation/commit. First call deadline is min(now+C, job_deadline-5s); skip if no time remains.
    Start repair only when remaining job time is at least C+5s, after pacing/semaphore acquisition and immediately before transport start. It receives a full C allowance.
    With defaults, a text repair needs 50s remaining; a photo repair needs 65s. Both provider subprocess and network calls inherit these deadlines. No reset to a
    provider's longer timeout, automatic transport retry or 200s repair is permitted.
    Deadline -> existing timeout sentence; preserved minor evidence -> existing saved timeout sentence; rate_limited/unavailable -> existing busy sentence from C5.1.
    Failed or budget-skipped structural repair -> fixed interface sentence: `I could not safely process that reply. Please send your request again.`
    Nothing normal commits. Save receipt issues, repair attempted/skipped status and actual transport counts even when timeout produces no answer. Target repair rate <3%.

15. Unified feed. GET /fuel/feed with the marker returns `{items:[Entry],next_before:string|null}`.
    limit remains 1..100, default 50; before is an opaque cursor from this projection, never interchangeable with legacy cursors. Entries are chronological within a page;
    initial page contains newest entries. Sort by durable admission sequence, not completion
    or eaten_at; tie-break by turn_id. One Entry groups the input and reply of one turn.
    Welcome sorts before all turns. Include historical C8 goals turns from durable turn storage, deduplicated by turn_id; never synthesize food from a goals document.
    Entry has exactly `{turn_id,at,role,kind,status,outcome,input,reply,reply_provenance,blocks}`.
    at is admission Time (creation Time for welcome); role is assistant. kind is turn|welcome. status is pending|done|failed. outcome is
    processing|ok|refused|restricted|adjusted|awaiting_confirmation|cancelled|failed|welcome.
    input is null for welcome/control-only taps, otherwise `{text:string,transcript:string|null,photo_ids:[ID]}`; text may be empty for media.
    reply is `{text:string,origin:"model"|"interface"}`. Empty text is legal only for
    processing, confirmation-only, or control-only state updates. Never show an empty bubble. reply_provenance is the span list from rule 13, [] for an interface reply.
    blocks is an array of the exact variants in rules 16 and 18; no text block duplicates reply. Example complete entry:
    ```json
    {"turn_id":"en_test","at":"2026-11-27T15:00:00Z","role":"assistant","kind":"turn","status":"done","outcome":"ok","input":{"text":"Test","transcript":null,"photo_ids":[]},"reply":{"text":"I am here. What would you like help with?","origin":"model"},"reply_provenance":[],"blocks":[]}
    ```
    Later reads refresh item/card states; historical reply text and provenance stay frozen.
    Historical compact/3 code replies have origin interface, historical goals/1 model text has origin model only if its receipt retained it verbatim; otherwise interface.
    Legacy records lacking provenance use [] and are exempt from compact/4 numeric coverage.

16. Item/confirmation/undo blocks. Reuse C9 discriminators confirm and undo.
    `{"type":"items","items":[Item]}` contains current affected items, at most one block;
    Item is `{item_id:ID,row_key:ID,version:ID,date:Date,eaten_at:Time,food:Food}`. Food uses all eight compact food keys with defaults materialized: kind
    non-null, details complete/non-null, custom an object (possibly empty), l a six-column
    array with nulls for unknown. Item names/assumptions remain literal data, without expansion.
    Removed items are absent; dates/amounts follow current state, without rewriting receipts.
    `{"type":"confirm","pending_id":"pa_move","question":"Move 31 items from Fri 27 Nov to Thu 26 Nov?","accept_label":"Yes","refuse_label":"No"}` is complete.
    Only this block appears while confirmation waits. Labels/questions are interface text.
    C9 expiry remains 30 minutes. A consumed/superseded/expired confirmation has no active
    block on feed refresh; its turn keeps an interface cancelled/unavailable status line.
    `{"type":"undo","turn_id":"en_food"}` is complete; show it only for a C9-revertible food change. Mixed turns can undo food only; proposal/goal state is unaffected.
    No goal-only turn gets undo. Existing spread and widget block shapes remain legal for save-for-later and explicit widgets, unchanged from C5; they are interface-owned.

17. Proposal lifecycle. Server alone creates pending at proposal commit, supersedes it
    atomically when another proposal commits, accepts it after a tap/verbal acceptance or a matching legacy PUT, expires it at created_at+goal_proposal_ttl, or conflicts it when the
    stored base revision changes. Expiry/conflict is reconciled before every read/accept. goal_proposal_ttl is a Go duration config string, default "24h", minimum "1s";
    refuse invalid/shorter values at startup. Freeze expires_at at creation; config changes
    do not extend existing proposals. Tests set a short TTL; no other test hook exists. Terminal states never transition again. Precedence while pending: minor restriction,
    revision conflict, expiry, then requested transition. Minor restriction makes an energy proposal conflicted with reason safety_restricted and suppresses its block.
    A changed draft makes the old pending proposal superseded unless replaced in that same transaction. PUT of the exact frozen document with matching base marks accepted;
    other successful PUT/DELETE marks pending conflicted. Repeated acceptance of an accepted id is a zero-effect success and never overwrites later goals.
    Durable events retain id, old/new states, reason, source turn and time. Keep the existing
    `consumer.goal_proposal/1` pending document pointer; clear it on terminal transition.
    Lifecycle history is durable account data, not inferred from the current pointer. App may show local accepting while a request is in flight; it is not a wire state.
    pending shows `Use it` and `Change it`. Other states show only Accepted, Superseded,
    Expired or Conflicted respectively, with disabled actions. Change it focuses the normal composer, sends nothing, and the later message carries proposal_id as context.

18. Proposal block has exactly `{type:"goal_proposal",proposal_id,state,base_revision,rows,notes,adjustments,expires_at}`.
    state is pending|accepted|superseded|expired|conflicted. notes is a literal data string,
    0..500 characters. Rows contain the union of before/after identities, existing order
    then new targets; maximum 48. Each row is `{key,label,before,after,unit,changed,raw}`.
    key is canonical target key; label is the built-in/custom label plus ` (weekly)` or ` (workout >= N min)` when applicable. before/after are formatted target strings,
    `not set` for absent target, `unknown` for unresolved. unit is kcal|g|mg|ml|count|servings.
    Row values use rule 13's neutral quantity/range forms, with no period suffix; labels
    and not-set/unknown strings stay English. Notes and metric labels are never expanded. changed is boolean comparing normalized full targets, not their rounded display.
    raw is `{before:Target|null,after:Target|null,before_value:number|null,after_value:number|null,before_range:[number,number]|null,after_range:[number,number]|null}`.
    Target is sparse C2 stored target; range is [low,high], with equal bounds for floor/cap.
    adjustments has 0..25 code facts `{key,field,reason,before,after,unit}`; key is target
    key or energy, field value|tolerance|baseline_kcal, reason energy_floor|energy_ceiling|
    energy_range, before/after finite numbers, unit kcal or fraction. No model clamp sentence.
    A pending block with one changed and two unchanged targets is pinned in `feed/proposal-pending.json`; it shows Energy 2400 to 2400, Protein 120 to 150,
    Fibre 30 to 30, with the corresponding raw targets and changed=false,true,false.
    All terminal-state fixtures retain those frozen rows and expires_at. Their state labels are interface text; they do not replace the original model explanation.
    Complete adjustment example: `{"key":"kcal_day_none","field":"value","reason":"energy_floor","before":900,"after":1800,"unit":"kcal"}`.

19. Welcome. Exact text: `You can log food here by text, photo or voice, ask questions, or set goals. What would you like to do?`
    Under the account guard, on the first unified feed read or first unified admission, whichever wins, insert once only if the account has no admitted turn and no welcome.
    Count all historical modes and failed/pending admissions. Accounts with turns never
    get a welcome. Store metadata `consumer.onboarding/1` with exactly `{welcome_turn_id:ID|null,completed_at:Time|null}`. completed_at becomes the first
    natural turn's admission time, not goal completion; existing accounts use their first
    admission time and null welcome_turn_id. Feed-read initialization uses null completed_at.
    Example: `{"welcome_turn_id":"welcome_account","completed_at":null}`. Welcome has kind welcome, outcome welcome, status done, role assistant, input null,
    reply origin interface, the fixed text, empty provenance and blocks; see feed/welcome.json.
    Store it atomically with metadata and ahead of a concurrent first turn. No model, quota, food, goals or separate welcome POST. Control taps do not complete onboarding.

20. Context and speed. Every unified model call sees the following logical names, regardless
    of compact encoding: turn (identity, revisions, local date/time/zone, mode, channel),
    message (full current text/transcript, photo identities), goals.document and revision,
    goals.notes, fixed_metrics, retained metric definitions, draft.facts, profile effective
    facts with sources/dates, safety.ineligible, goal_basis (complete, missing, bmr, tdee,
    floor), goal_template when computable, pending_proposal (id/base/document/expiry), linked_proposal if supplied, pending_confirmation, onboarding, days.today/yesterday
    (ids/versions, effective amounts, all nutrients/custom unknowns, complete totals),
    week (Monday through today complete totals/unknown counts), evaluated targets including
    canonical keys, each target's period and remaining, selected plans, recent foods, staples/lever_settings,
    duplicate guards, pinned undo candidate, current/evidence photos, history, unresolved
    structured asks, reference bindings and input_quantities. Actual client capabilities
    include channels and supported controls; never instruct a Telegram user to find an app view.
    Required instructions: answer in the current message's language; write target periods in that language outside references; prefer words for near dates; describe unknowns
    in words rather than reference null (`?` is fallback). Card/interface text stays English.
    Merge facts already present in the document/profile with draft/safety before calculating
    missing; profile-only accounts must not be asked again for the same supplied fact. Budget is 8,000 text tokens excluding image tokens, including instructions/schema and
    current message. Allocation targets: instructions/schema 2,000; goals/facts 1,500; days 2,000; history 1,200; pending/references 800; week/time/capabilities 500.
    Use provider tokenizer when available, else conservative UTF-8 byte count as tokens; record method, serialized bytes and actual usage. If protected content cannot fit,
    use large-input budget 24,000, never silently truncate current message/goals. History is last six completed exchanges, at most twelve lines and 1,200 tokens,
    ordered by admission with turn ids. Truncated historical paste has truncated=true.
    Every bounded collection has `{items,complete:boolean,omitted_count:integer,unavailable:boolean}`;
    complete iff read succeeded and omitted_count=0. Unavailable is not an empty result. Trim oldest history first, unrelated recent foods, unselected old plans, unselected
    staples, then oldest unselected item rows. Protect safety, full goals/notes, current input, selected items/versions, plans, pending state and their reference bindings.
    Totals remain complete despite omitted rows. Retain a complete server-side pinned day selection for move_day; never select later arrivals. Other missing individual
    mutation evidence requires clarification. Drop alias bindings with dropped evidence.
    If protected content exceeds 24,000, no call or normal effects; failed interface reply
    from rule 14 with issue context_limit. No hidden summarizer. Measure tokens and timing.
    Release gates retain text p50/p90 <=12s/20s, photo <=20s/35s, large paste p90 <=60s,
    excluding deliberate pacing, at least twenty samples per cohort, no food-log slowdown.

21. Receipt v2. Every terminal compact/4 admission, including failures and controls, stores
    one immutable `fuel.turn.receipt/2`. Storage may use the failed-turn outcome slot for
    failures; the read-only suite inspector returns it as artifacts.receipt. No public debug
    endpoint. Complete examples are receipts/goal-proposal.json and receipts/food-repair.json.
    Measure compact UTF-8 serialized bytes: a question about 2 KiB, a three-item food log
    under 8 KiB; above 256 KiB is a defect. Do not retain unrelated state for convenience.
    Exact top-level fields: schema, turn_id, client_id, request_hash, profile, context_id,
    admitted_at, completed_at, http_status, status, outcome, input, normalized_operations,
    food, goals, proposals, pending, plans, reply, reply_provenance, display_fields, reference_bindings, execution, quota, safety, issues. profile is compact/4 even for
    controls; context_id is nullable only for zero-call controls. status/outcome use rule 15
    terminal enums; http_status is the stored terminal HTTP status, 200 or rule 5 errors.
    input is `{text,transcript,photo_ids,proposal_id,proposal_action,confirm,local_time,mode,intent_hint,intent,image_sha256,audio_sha256}`. transcript, proposal_id, proposal_action, confirm,
    local_time, mode, intent_hint, intent and audio_sha256 are nullable; absent text is "".
    local_time is the submitted offset RFC3339 string; mode is goals|null; intent_hint is
    log|ask|later|null; intent is later|null. image_sha256 is an ordered array of original
    upload hashes; audio_sha256 hashes original audio. Action/confirm use request shapes.
    request_hash hashes this normalized input with photo_ids removed (allocated ids are not request identity); trims text/local_time like ingress and preserves media order.
    normalized_operations is the validated compact operation list with defaults materialized,
    preserving original op_id/groups and literal data; provider-null target/document slots become sparse C2.
    Empty on structurally invalid final answers. Freeze move_day selection in food changes,
    never rewrite it as model-selected individual moves. Goal source patches remain patches;
    proposals retain the resulting complete document. No stored_answer is needed for replay.
    food is exactly `{scope_dates:[Date],days:[Day],changes:[Change]}`; no item snapshots.
    scope_dates is the sorted union of dates operations touched and resolved references
    read; a week reference adds Monday..today. No food/date reads means all three arrays empty.
    Day is `{date,before:Totals,after:Totals}`; Totals is `{values:{metric:number},unknown:{metric:integer}}`.
    Include all fixed and retained metrics, zero unknown counts explicitly. Values are known
    subtotals, not a substitute for null when unknown>0. Change is `{op_id,kind,before:Item|null,after:Item|null}`.
    Include only actual food effects in changes, both null forbidden. days contains one Day per scope date. Move stores old/new identities and dates on its two sides.
    goals is `{before:GoalState,after:GoalState,draft_before:object|null,draft_after:object|null}`;
    GoalState is `{document:object|null,revision:Revision|null}`, sparse C2, byte-hash revision.
    Always retain both revisions. Documents are non-null only when the turn accepted or
    cleared goals or created a proposal; then before.document is the base and after.document
    is the committed goals document, null if absent. Otherwise both documents are null.
    Draft uses C8 `{facts,updated_at}`. proposals is `{snapshots:[Proposal],events:[Event]}`; snapshot is
    `{proposal_id,base_revision,document,created_at,expires_at,state}` with sparse C2 document.
    Event is `{proposal_id,from:null|state,to:state,reason,turn_id:ID|null,at:Time}`;
    reason is created|accepted|replaced|draft_changed|revision_changed|expired|safety_restricted.
    Snapshot only proposals created or moved to another state by this turn; read-only proposal references use safety.facts instead. A new pending event has from null.
    pending is null or `{pending_id,source_turn_id,expires_at,reply:Branches}`. The private
    pending record additionally freezes validated operations, source revisions and selection;
    never store a raw model answer as executable authority. Confirmation receipts link source.
    plans is 0..32 `{op_id,id,version,label,date,consumable,items:[Food],totals:Totals}`;
    comparison estimates persist here even if not consumable or publicly shown as a block. reply is `{origin,text,selected_key,branches,source_turn_id}`; selected_key is
    ok|fail|restricted|adjusted|null, branches is rule 6 object or null if no valid answer,
    source_turn_id is this turn for model text, original pending turn for deferred ok,
    null for interface. Public reply uses only origin/text. No invented model text on taps.
    display_fields is an array `{field:string,text:string,reply_provenance:[Span]}` using JSON
    Pointer paths into normalized_operations for ask choice labels only; text is resolved,
    while normalized_operations retains the label template. No data-field display entries.
    reference_bindings is an array `{reference,state,source_path,source_revision,raw_value,unit}`;
    state is before|simulated_after|receipt; source_path is JSON Pointer into this receipt,
    raw_value/unit match Span. Persist only receipt/before bindings in final receipts. Bind to values in days, changes or safety.facts; do not copy whole source objects.
    Freeze other referenced values, including target/proposal ranges, unchanged item names,
    plan values and external profile/basis/input facts in safety.facts. Source revisions still identify the pinned source. Store only facts needed by displayed references.
    Input token facts preserve original token text. Tests verify numbers using API state
    read before/after the turn together with receipt days, changes, bindings and safety.facts.
    Every displayed reference has exactly one binding; repeated uses have separate spans.
    Data fields are never reference templates; no name-resolution or alias dependency graph.

22. Execution evidence keeps existing names attempts, input_tokens, cached_input_tokens,
    output_tokens, reasoning_tokens, provider_ms, code_ms, profile. Add calls, repair,
    timing, context and issues. Counts are nonnegative integers; milliseconds nonnegative numbers.
    attempts counts actual transport starts, including failures, never polling/ASR.
    calls is 0..2 `{index:1|2,kind:"initial"|"repair",started_at:Time,duration_ms:number,timeout_ms:integer,outcome:"ok"|"timeout"|"rate_limited"|"unavailable"|"invalid_output",input_tokens:integer|null,output_tokens:integer|null}`.
    Unknown per-call token counts are null; legacy aggregate counters sum reported counts.
    repair is `{attempted:boolean,status:"not_needed"|"succeeded"|"failed"|"skipped_budget",issues:[Issue]}`.
    Issue is `{code:string,field:string,detail:string|null}`; field is a JSON Pointer. execution.issues is the repair-independent array of optional-branch drops from all
    answers in arrival order: `{code:"branch_dropped",field:"/reply/fail",detail:"numeric_literal"}`.
    field is /reply/fail, /reply/restricted or /reply/adjusted. Record one entry per failing
    branch per answer, branches in that order; choose the first applicable detail in order
    ref_syntax, ref_unknown, ref_unavailable, numeric_literal. Stored branches are null after dropping.
    Top-level issues holds final refusal/failure issues, [] on success; repair.issues retains
    initial faults on a successful repair. Code enum is schema|ref_syntax|ref_unknown|
    ref_unavailable|numeric_literal|photo_required|invalid_operation|context_limit| stale_revision|safety_restricted|confirmation_unavailable|proposal_unavailable|
    transport_timeout|transport_busy|commit_failed|interrupted|branch_dropped. detail is a validator code,
    never model text. timing is `{queue_ms,upload_ms,transcription_ms,model_ms,code_ms,total_ms}`.
    total_ms here ends at receipt construction; response telemetry may include commit/render.
    context is `{budget_tokens:8000|24000,estimated_tokens:integer,serialized_bytes:integer,
    estimator:"provider"|"utf8_bytes",history_exchanges:integer,omitted_items:integer}`.
    Calls and issue fields are normative evidence, replacing inference from debug suffixes.

23. Quota and safety evidence. quota is `{turns:0|1,photos:0|1,reservation_client_id:string|null}`.
    Natural language costs one turn, plus one photo turn if it contains any image, as today.
    Repair is not another quota turn. Confirmation/proposal taps, buttons, explicit revert
    and welcome cost zero, including refusals. Replay records no new receipt or charge.
    safety is `{before_ineligible:boolean,after_ineligible:boolean,evidence:[Evidence],facts:[Fact]}`.
    Evidence is `{source:"message"|"answer",attempt:0|1|2,field:string,age_years:integer}`,
    field is the raw JSON Pointer, age 0..17; message uses attempt 0. Birth-year evidence stores the age computed by the existing scan. Duplicate-key paths may repeat.
    Fact is `{reference:string,value:number|string|null|[number,number],unit:string,source_revision:Revision}`
    and freezes only referenced values not directly bound in days/changes. For input.qN, value is the
    exact token string, unit from extraction; binding source_path points at this value. Retain every admitted input and any sticky evidence even when normal operations fail.
    A question may write admission/receipt/onboarding metadata, but no domain mutation.

24. Build 60. With the switch on, mode goals maps to compact/4 with the same text,
    client_id, calendar and account, plus trusted `allowed_operations` limited to goal_facts, ask, propose_goals, accept_proposal, clear_goals. It retains text-only
    ingress and food-write prohibition. It is a capability restriction, not another prompt pipeline. No mandatory interview or old automatic completing proposal survives.
    It returns legacy LogResponse/entry shapes unless the marker is present. Map resolved reply to `{type:"text",text}`; map a visible pending proposal to C8
    `{type:"goals_proposal",proposal_id,base_revision,document,summary}` with code summary.
    Emit base_revision:null explicitly for absent goals. On terminal cards, return reply text alone to legacy clients; never return an obsolete actionable document.
    PUT/DELETE /fuel/goals retain C7 request/response/status, direct authority, zero model
    calls and zero turn quota. DELETE remains a direct legacy action, not clear_goals. They participate in guarded lifecycle events and clear the draft as today.
    Legacy /goals and /done Telegram mode commands map to the same restriction adapter.
    Other unmarked clients receive today's food items, text/confirm/undo blocks and snapshots;
    pending new proposals use the C8 block above. Old C8 goals turns remain hidden there.

25. Compatibility and rollback. Retain all old decoders, receipt/1 reading and replay.
    Never reinterpret an old receipt using compact/4 rules or retroactively add provenance.
    Off stops new compact/4 model admissions and feature advertising, not its readers,
    replays, pending confirmation execution or proposal taps already issued by this server.
    The marker still reads both projections and completes existing controls after rollback;
    proposal_id is then unavailable for new text, returning 409 `proposal_unavailable`.
    Replays return the original stored receipt with zero calls; feed reads may overlay card
    lifecycle/current food state. Do not change immutable receipt state to implement a feed.
    Before any public replay/feed projection, recheck current minor safety: suppress energy
    proposal blocks and referenced energy guidance, replacing the affected reply with the
    existing C7 interface restriction sentence and empty public provenance. Keep original receipt bytes for audit, never resurrect a pending proposal. This is the deliberate
    safety exception to frozen public replay bytes; stored receipt replay stays immutable.

26. Fixed interface sentences of C10. These are English, origin interface, with empty
    provenance and selected_key null. They are exempt from rule 12. Exact text and trigger:

    - Welcome, rule 19: `You can log food here by text, photo or voice, ask questions, or set goals. What would you like to do?`
    - Failed or skipped structural repair (also context_limit), rule 14: `I could not safely process that reply. Please send your request again.`
    - Null/dropped fail, rule 11: `I could not make that change. Nothing was changed.`
    - Timeout without retained minor evidence, protocolTimeoutSentence in protocol_recovery.go: `That took too long, so nothing was changed. Try again with a smaller request.`
    - Timeout with retained minor evidence, protocolTimeoutSavedSentence in protocol_recovery.go: `That took too long. Your message was saved, but no change was made. Try again with a smaller request.`
    - Transport rate_limited/unavailable, protocolBusySentence in protocol_recovery.go: `Fuel is busy right now. Nothing was logged. Please try again in a minute.`
    - Null/dropped restricted or safety-suppressed public replay, goals.EnergySuspendedSentence in goals/types.go (C7): `Energy goals are unavailable under age 18; please discuss nutrition goals with a clinician. If your age was entered by mistake, ask the person who runs this Fuel server to reset it.`
    - Processing, existing protocol_recovery.go line: `Still processing this entry.`
    - Cancelled confirmation, existing protocol_pending.go line: `Cancelled. Nothing changed.`
    - Unavailable/superseded/expired confirmation, existing protocol_pending.go line: `This confirmation is unavailable. Please send your request again.`
    - Photo attached to a fix confirmation, existing protocol_pending.go line: `Please confirm this change without a photo.`
    - Photo attached to a remove/move confirmation, existing protocol_pending.go line: `Please send the removal or move request as text without a photo.`
    - Unavailable proposal HTTP error, rule 5: `This proposal is no longer available.`

    No adjusted fallback sentence exists; select ok and keep outcome adjusted. Card labels,
    states, dynamic confirmation questions and row strings remain code-owned under rules 16-18.
