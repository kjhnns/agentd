# Fuel build 57 response compatibility

Decoder audit, 2026-11-25. Source: the supplied read-only checkout
`/home/johannes/work/fuel-b55/Sources/FuelCore/`. The directory name does not
identify the build; this audit treats the supplied source as build 57, as requested.
The binding additive rule is in `2026-11-fuel-consumer.md`. The existing server
contract remains `2026-10-fuel-api.md`.

The executable guard is `internal/fuel/compat57_test.go`. It uses the service's
HTTP handler and in-process fake transports, with temporary stores in both default
journal mode and local SQLite mode. `testdata/compat57/log-model.json` is a model
answer fixture, not a server-response golden. No production code changes.

## Reading the tables

Required means a missing key or JSON null makes the enclosing Swift decode throw.
A Swift initializer's default argument does not make a synthesized decoder field
optional. Explicit `decodeIfPresent`, fallback values and `try?` do.

Types below are JSON types. `integer` means an integral JSON number representable
as a Swift 64-bit `Int`, not a quoted number or Boolean. All dates and timestamps
are strings on decode. Enums in these responses accept unknown strings. A required
array can be empty, but cannot be null. Each element must satisfy its element type.
Unknown object keys are ignored.

An optional key may be absent or null. Unless a decoder catches its error with
`try?`, a present optional value must still have the right type and satisfy its
nested type. The shared types below apply at every occurrence, including arrays,
embedded snapshots and tagged blocks. Optional screen data is listed separately
from fields that fail the whole response.

In the Go tables, `?` marks an optional key, `[]` visits every array element, `*`
visits every dictionary value, and `@key=value` selects a tagged block. Tables
compose shared types with explicit prefixes. They also validate selected optional
values when present, including item cards and day snapshots whose decode errors
Swift would swallow. They do not require those optional containers to exist.

## Response roots

| Response | Swift type and file | Required keys and JSON types |
| --- | --- | --- |
| `POST /fuel/log` (200 and 202), `POST /fuel/relog`, `POST /fuel/spread/{id}/tap`, `POST /fuel/spread/{id}/apply` | `LogResponse`, `Models.swift`; routing in `APIClient.swift` | `status`, `entry_id`, `intent`: string; `photo_ids`: array of string; `items`: array of ItemState; `blocks`: array of Block; `snapshot`: Snapshot object |
| `POST /fuel/fix`, `/fuel/fraction`, `/fuel/undo`, `/fuel/recalibration/revert` (200) | `MutationResponse`, `Models.swift` | `snapshot`: Snapshot object |
| The same food mutations (202) | `PendingBody`, `Models.swift`; `FuelClient.mutation`, `APIClient.swift` | `status`: string |
| `GET /fuel/entry/{id}` (200 and 202) | `EntryResponse`, `Models.swift` | `status`, `entry_id`: string; `items`: array of ItemState; `blocks`: array of Block; `snapshot`: Snapshot object |
| `GET /fuel/snapshot` | `Snapshot`, `Models.swift` | See Snapshot below |
| `GET /fuel/day` | `DayPage`, `Day.swift` | No required root key. Root must be an object. Present `items` or fallback `rows` must be an array of DayRow |
| `GET /fuel/week` | `WeekPage`, `Week.swift` | `as_of`, `date`, `today`: string; `week`, `last7`: WeekPeriod object |
| `GET /fuel/feed` | `FeedPage`, `Models.swift`; presentation in `Feed.swift` | `items`: array of FeedItem |
| `GET /fuel/recent` | `RecentPage`, `Models.swift` | No required root key in object form. Present `items` must be an array of RecentItem. A bare array of RecentItem is also accepted |
| `GET /fuel/frequent` | local `Page` in `FuelClient.frequent`, `APIClient.swift`; `FrequentMeal`, `Frequent.swift` | `items`: array of FrequentMeal |
| `GET /fuel/spreads` | `SpreadsPage`, `Spread.swift` | `spreads`: array of SpreadWithCounts |
| `GET /fuel/spread/{id}` | `SpreadWithCounts`, `Spread.swift` | `spread`: Spread object; `counts`: object whose values are numbers |
| `GET /fuel/records?type=...` | `RecordsPage`, `Records.swift` | `type`: string. Present `records` must be an array of FuelRecord |
| `GET /fuel/record/{id}` (200, including pending writes) | `RecordState`, `Records.swift` | `status`: string. Present `void` must be an object with string `status`; present `record` must be a FuelRecord object. Swift catches failures of these two optional objects |
| `POST /fuel/record`, `POST /fuel/record/void` (200 and 202) | `RecordResponse`, `Records.swift` | No required root member. Root must be an object. The guard checks present `status`, `record_id` (string), `record` (FuelRecord), and `review` (Instruction) |
| Non-2xx answers on FuelClient routes | `APIErrorBody`, `APIErrorBody.Detail`, `Models.swift`; `FuelClient.send`, `APIClient.swift` | `error`: object with `code`, `message`: string and `retryable`: Boolean |

Optional response fields that affect presentation or follow-up:

- Log: `transcript` (string) supplies recognized speech; `counts` (dictionary of
  numbers) updates spread counts. `latency_ms` (Latency object) is optional for
  decoding; it is timing metadata rather than a food-screen requirement. When
  present, all five integer keys `upload`, `asr`, `model`, `write`, `total` are
  required by `Latency` in `Models.swift`.
- Completed food mutation: `item` (ItemState object) refreshes the affected card.
  Its entire decode is caught with `try?`. `blocks` (array of Block) defaults to
  empty when absent/null, removing reply text and widgets; malformed present blocks
  still fail the response. Pending mutation: `entry_id` (string) identifies the
  entry to poll. A 202 is not decoded as a completed MutationResponse.
- Entry: `photo_ids` (array of string) defaults to empty, removing photos;
  `recalibration` supplies second-opinion badges and actions, described below.
- Day: `date` (string) defaults to empty; `items` then `rows` default to an empty
  list; `snapshot` (Snapshot) is caught with `try?`, so missing or malformed data
  removes the totals strip. The server currently emits `items`; the guard preserves
  that shape rather than replacing it with the client's alternate `rows` form.
- Feed: `next_before` (string) supplies the pagination cursor. FeedItem optional
  fields are below.
- Recent: absent/null `items` becomes an empty list. This loses repeat buttons,
  despite successful decoding. Frequent has no optional root fields.
- Records: absent/null `records` becomes an empty list; `info` (string) supplies an
  information link. `clinician` supplies instructions and review rules; failures are
  caught. Its shapes are described below.

## Shared snapshot and item types

All types in this table are in `Models.swift`, except Unit in `Spread.swift`.

| Swift type | Required keys and JSON types | Optional keys and effect |
| --- | --- | --- |
| Snapshot | `revision`: integer; `as_of`, `data_as_of`, `date`, `day_type`: string; `macros`: array of Macro; `day_score`: DayScore object; `week`: Week object; `weight`: Weight object; `body_fat`: BodyFat object; `streaks`: Streaks object; `missing`: array of string | `next_action`: NextAction object, absent means no suggestion; `intake`: array of Macro, absent means no legacy fluids/caffeine/alcohol data. V7 fields below select richer cards |
| Macro | `key`, `label`, `unit`, `kind`, `status`: string; `consumed`: number; `unknown_rows`: integer | `target`, `pace_target_now`: number; absent means no target/pace marker |
| NextAction | `key`, `by`, `text`: string; `grams`: number | None |
| DayScore | `hit`, `of`: integer | None |
| Week | `strength_sessions`, `strength_target`, `runs`: integer; `run_km`: number | `strava_as_of`: string, freshness context |
| Weight | `points`: array of WeightPoint | `avg7_kg`, `delta7_kg`: number, summary and change labels |
| WeightPoint | `date`: string; `kg`: number | None |
| BodyFat | `points`: array of BodyFatPoint | `latest_pct`: number; `latest_date`: string, latest reading label |
| BodyFatPoint | `date`: string; `pct`: number | None |
| Streaks | `protein_g`, `sat_fat_g`, `fiber_g`: integer | None |
| ItemState | `item_id`, `item`, `portion_basis`: string; `needs_fraction`, `undone`: Boolean; `effective`: MacroValues object; `actions`: array of string | See item fields below |
| MacroValues | No required member; the value itself must be an object | `kcal`, `protein_g`, `carbs_g`, `net_carbs_g`, `fat_g`, `sat_fat_g`, `fiber_g`, `volume_ml`, `caffeine_mg`, `alcohol_g`: number. Missing/null means unknown, not zero |
| Unit | `label`, `plural`: string | `g`, `ml`: number; missing means unknown unit mass/volume. The server's exactly-one-positive rule is stronger than the Swift decoder |

ItemState optional fields:

- `value_id` (string) is stored-row identity metadata.
- `portion_g`, `fraction` (number) affect portion and fraction labels. The seven
  nutrient keys listed in MacroValues also occur directly on ItemState as optional
  numbers. `effective` carries the current numbers after correction.
- `kind` (string), `volume_ml`, `caffeine_mg`, `alcohol_g` (number) affect drink
  presentation and intake. Missing kind does not identify an item as a drink.
- `spread_id`, `dish_id` (string), `unit` (Unit object), `unit_count` (number) provide
  dish association, grouping and unit labels. A present Unit requires both labels.
- `check` (string) supplies the plausibility warning. `levers` (ItemLevers object,
  `Day.swift`) supplies lever and coffee text. ItemLevers requires an object but no
  particular member; it reads numeric amount keys and optional string `brew_method`
  leniently. Removing values removes the corresponding line.
- `recalibration` (Recalibration, `Recalibration.swift`) supplies state/summary,
  confidence, reason, before/after amounts, delta and revert controls. Its decoder
  never throws. `state`, `summary`, `confidence`, `reason`, `by`, `item_id` are strings;
  `can_revert` is Boolean; `from`, `to` are RecalValues objects with optional numeric
  `portion_g` and seven nutrient keys; `deltas` is a dictionary of nullable numbers;
  `items`, `suggestions` are arrays of Recalibration. Missing/malformed members use
  empty values, unknown state, nil or false. Entry and DayRow reuse this type.

## Tagged reply blocks

`Block`, `WidgetBlock`, `WidgetPayload` and private `MacrosData` are in
`Models.swift`. Every Block requires string `type`. The tag controls the rest:

| Tag | Additional required keys |
| --- | --- |
| `type=text` | `text`: string |
| `type=spread` | `spread`: Spread object |
| `type=widget` | `widget`, `as_of`, `date`: string; `revision`: integer |
| Unknown type | None; block is ignored |

For a widget, its `widget` tag determines `data`:

| Widget tag | Data requirement |
| --- | --- |
| `macros_today` | Required object with `macros`: array of Macro and `added`: dictionary of nullable numbers |
| `next_action` | Optional NextAction object; absent/null means no action |
| `weight_trend` | Required Weight object |
| `body_fat_trend` | Required BodyFat object |
| `week` | Required Week object |
| `streaks` | Required Streaks object |
| `fluids` | Required array of Macro |
| Unknown widget | No data requirement; widget metadata is still required |

## Day, feed, recent and frequent elements

| Swift type and file | Required keys and JSON types |
| --- | --- |
| DayRow, `Day.swift` | `row_key`, `item`: string |
| FeedItem, `Models.swift` | `id`, `at`, `role`: string |
| RecentItem, `Models.swift` | `key`, `item`, `last_eaten_at`: string |
| FrequentMeal, `Frequent.swift` | `key`, `last_eaten_at`: string; `times`: integer; `items`: array of RecentItem |

DayRow optional screen data: `recent_key` (string) enables repeat; `item_id`,
`entry_id` (string) identify the Fuel item/entry, with row_key as the Fuel item
fallback. `at` then `eaten_at` (string) supplies time, else empty. `kind` (string),
`portion_g`, `volume_ml`, `caffeine_mg`, `alcohol_g` (number), `macros` (MacroValues
object) supply amounts; absent macros becomes all unknown. Caffeine and alcohol
fall back to their macro values. `photo_ids` (array of string) falls back to
`photo_id` (string) when absent or empty. `source` (string) supplies origin.
`actions` (array of string) controls delete/fix/repeat; absence assumes permissions.
The dish association keys have the ItemState types above. `check`, `portion_basis`
(strings), `levers` and `recalibration` supply detail and warnings; the first three
are decoded with `try?`.

FeedItem optional screen data: `text` (string), `photo_ids` (array of string),
`entry_id` (string), `items` (array of ItemState), `blocks` (array of Block). The
arrays default to empty, losing their content. `intent_hint` then `intent` (string)
supplies the marked input intent. `via` (string) identifies Telegram origin.
`Feed.swift` contains presentation and merge logic, not another server wire decoder.

RecentItem optional screen data: `times` (integer) defaults to 1 and changes ranking;
`macros` defaults to all unknown; `portion_g`, `volume_ml`, `caffeine_mg`, `alcohol_g`
(numbers), `kind`, `photo_id`, `source` (strings) supply labels, drink handling,
photos and origin. Dish association uses the shared optional keys above.
No `Recent*.swift` source file exists in the supplied `Sources/FuelCore`; these
wire decoders live in `Models.swift`. `Frequent.swift` uses RecentItem for both
server results and the recent-list fallback.

## Week elements and optional cards

All these types are in `Week.swift`.

| Type | Required keys and JSON types | Optional screen data |
| --- | --- | --- |
| WeekPeriod | `from`, `to`: string; `budgets`: array of WeekBudget | `days`: array of WeekDay, defaults to empty; `incomplete_days`: integer; `consumed_is_partial`: Boolean, completeness context |
| WeekBudget | `key`: string; `consumed`: number; `days`: array of DayCell | `label`: string defaults to key; `unit`, `kind`: string default to empty/unknown; `info`: string; `days_met`, `days_judged`, `unknown_rows`, `mean_days`: integer; `mean`, `mean_target`, `target`, `remaining`, `pace_now`: number; `target_estimated`: Boolean. Missing values remove labels, totals context, target/pace and mean summaries |
| DayCell | `date`: string | `actual`, `target`: number; `unknown_rows`: integer; `estimated`: Boolean; `result`: string defaults to unknown, removing the verdict |
| WeekDay | `date`: string | `weekday`: string defaults to a label derived from date; `state`: string defaults to empty; `day_type`, `day_class`: string; `estimated`, `complete`: Boolean |
| WeekStrength | `sessions_target`: integer; `week`, `last7`: StrengthPeriod object | `rule`, `info`: string; `session_min_sets`: integer |
| StrengthPeriod | `sessions`: integer; `days`: array of StrengthDay | `sets`: integer; `reps`: number; `by_variable`: array of StrengthVariable |
| StrengthDay | `date`: string; `session`: Boolean | `sets`: integer; `reps`: number; `strava`: Boolean |
| StrengthVariable | `name`: string; `sets`: integer; `reps`: number | None |

WeekPage optional `data_as_of` (string) is freshness metadata. `missing` (array of
string) defaults to empty. `strength` is decoded with `try?`; missing or malformed
nested requirements remove the strength card, not the whole week. WeekPeriod's
`days` array and all WeekBudget/DayCell/WeekDay optional members catch malformed
values too. Required dates still matter when those element decoders run. `context`
is not decoded by this build.

## Spread elements

All these types are in `Spread.swift`.

| Type | Required keys and JSON types | Optional screen data |
| --- | --- | --- |
| Spread | `spread_id`, `created_at`, `title`: string; `photo_ids`: array of string; `dishes`: array of Dish | `entry_id`: string, source entry association |
| Dish | `dish_id`, `name`, `kind`: string; `photo_index`: integer; `unit`: Unit object; `per_unit`: MacroValues object | `x`, `y`: number, photo pin; `levers`: ItemLevers object, lever detail |
| SpreadWithCounts | `spread`: Spread object; `counts`: dictionary of numbers | None |

A dictionary may be empty on decode. Missing individual dish counts changes count
presentation and draft/removal availability, even though it does not throw. The
server contract's dish count, photo count, identifier, unit and nutrient bounds are
stronger than decoder requirements; this guard does not duplicate their validation.

## Records and record mutations

`FuelRecord` in `Records.swift` requires `record_id`, `type`, `measured_at` (strings)
and `data` (RecordData object). `pending` (Boolean) is optional and supplies the
saving state. RecordData requires no member; these optional values supply the row:
`systolic_mmhg`, `diastolic_mmhg`, `pulse_bpm` (integers), `context`, `category`,
`note` (strings), `present` (Boolean), `waist_cm` (number). Missing values can show
question marks or fallback category text rather than failing the list.

For blood pressure, `clinician` is an object mapping context to an optional
Instruction. Instruction requires `text` (string), with optional `set_by`, `set_on`
(strings) supplying attribution. For symptoms, `clinician.rules` is an optional
array of the private RecordsPage.Rule type: `category`, `text` are required strings;
`set_by`, `set_on` are optional strings. Malformed clinician data is caught, leaving
no instructions/rules. This does not make clinician fields required at the response
root.

`POST /fuel/record` and `/fuel/record/void` use RecordResponse, also in
`Records.swift`. No root key is fatal to decoding: missing/malformed string `status`
becomes unknown; `record` (FuelRecord), `review` (Instruction), `record_id` (string)
are caught with `try?`. They affect saving state, the displayed record and review.
These record mutation shapes differ from the food MutationResponse. The scenario
creates each record type through HTTP to populate all three records reads.

Fix-round coverage also checks both record mutation responses and
`GET /fuel/record/{id}` through the real handler for all three record types.
"Pending", "completed" and "voided" name test scenarios, not new wire enum values:

| Scenario | Save/void HTTP status | Poll HTTP status | Poll `status` | Poll `void` |
| --- | --- | --- | --- | --- |
| Pending record | 202 | 200 | `pending_reconciliation` | null |
| Completed record | 200 | 200 | `done` | null |
| Voided record | 200 | 200 | `done` | `{"status":"done"}` |
| Pending void | 202 | 200 | `done` | `{"status":"pending_reconciliation"}` |

This follows section 18.4 of the older API contract. The status of the original
write stays `done` when its removal finishes. A pending void must not replace that
original status. Pending writes and voids use the journal mode's failing Variables
transport. Local SQLite writes commit synchronously, so the live local scenarios
cover completed and voided records. All polling scenarios assert a present record
with its original identity and the correct pending flag. Mutation scenarios assert
the status and record identity the outbox needs to finish or poll, although those
keys are not fatal to RecordResponse decoding.

Error decoding is caught with `try?` by FuelClient.send. Losing any required key
discards the entire structured error, including the message and explicit retry
decision. FuelError then falls back to the HTTP status. The guard therefore checks
all four paths, including a Boolean `error.retryable` when it is false. Live cases
cover 400 bad input, 401 authentication, 404 record lookup, 409 idempotency conflict,
502 rejected upstream write (not retryable), and 503 startup busy (retryable).
`Retry-After` is an optional HTTP header, not a required JSON field.

## V7 snapshot fields and the watch

`Snapshot` tries `SnapshotV7(from:)` at the same JSON root with `try?`. Consequently
none of these keys is required for the whole snapshot. Removing them can still
change the dashboard and watch. Types in this table are in `SnapshotV7.swift`,
except Macro, DayScore and NextAction in `Models.swift`.

| Key/type | Fields needed to retain that decoded part | Optional fields and screen effect |
| --- | --- | --- |
| `budgets`: array of Budget | V7 marker; each Budget needs every required Macro field above | Budget `provisional`: Boolean defaults false; `basis`, `info`: string. Absent/malformed budgets loses all v7 data and selects legacy cards |
| `day_class`: string | None | Missing removes the day classification label |
| `budget_score`: DayScore | `hit`, `of`: integer | Missing removes score |
| `budget_next_action`: NextAction | `key`, `by`, `text`: string; `grams`: number | Missing removes action |
| `levers`: array of Lever | `key`, `label`, `unit`: string; `consumed`: number | `untagged_rows`, `covered_days_7`: integer; `avg7`, `reference`: number; `info`: string. Missing array becomes empty; missing members remove coverage, mean, reference or link |
| `coffee`: Coffee | `today`, `last7`: dictionaries of integers | `default_method`, `info`: string; absent object removes coffee context |
| `energy`: Energy | `state`: string | `target`, `maintenance_kcal`: number; `drift`: Boolean; `info`, `calibration_info`: string; `calibration`: Calibration object. Missing values remove target, drift/calibration explanation or links |
| Energy `calibration`: Calibration | `state`: string | `days`, `days_needed`, `weigh_days`: integer; `blocked_by`: array of string; `food_record_info`: string; `candidate`: Candidate object |
| Calibration `candidate`: Candidate | `kcal`: number | `uncertainty_kcal`: number; missing candidate removes the candidate estimate |
| `strength`: SnapshotStrength | `sessions`, `sessions_target`: integer | `info`: string; `week`: WeekSets object requiring `sets`: integer and `reps`: number. Missing removes strength details |
| `context`: SnapshotContext | No required member | `fluids_ml`: Amount object requiring `consumed`: number; missing loses v7 fluids |

Each optional top-level v7 part catches its own decode failures. A failure within
Energy, for example, discards Energy, not the whole Snapshot. `week_budgets` and
other unmodeled server additions are ignored by this build.

`FaceSnapshot` and `FaceBudget` in `WatchFace.swift` are local cache/transfer models,
not additional HTTP response decoders. FaceSnapshot projects v7 budgets when
available, otherwise legacy macros; fluids come from `context.fluids_ml.consumed`,
otherwise legacy `intake`. Missing targets remove target/pace markers and may
replace the carbohydrate slot with fluids. No extra server key is required by
WatchFace beyond the audited Snapshot.

The fix-round `compat57WatchSnapshot` table adds checks for present `budgets`
(array of Macro-shaped Budget objects) and present `context.fluids_ml.consumed`
(number). It keeps both containers optional for older snapshots. Live tests use
legacy and schema 2 targets, and require populated v7 budgets and fluids in the
v7 scenario. The populated snapshot scenario also runs against local SQLite.
Budget's `provisional`, `basis` and `info` are not used by FaceSnapshot and are not
part of this added watch table.

### Watch app and complication reads

The source audit includes `Watch/Sources/WatchModel.swift`,
`WatchShared/Sources/SharedStore.swift`, and
`WatchWidgets/Sources/FuelWidgets.swift`, in addition to FuelCore. There is no
separate complication HTTP decoder. SharedStore's FaceFetch calls
`FuelClient.snapshot()`, decodes the full Snapshot, projects a FaceSnapshot, and
stores it in WatchVault. The complication calls FaceFetch when its cache is stale.

| Consumer | Server response decoded | Guard and required keys |
| --- | --- | --- |
| WatchModel and FaceFetch; complication refresh | `GET /fuel/snapshot`: Snapshot | `compat57WatchSnapshot`; all Snapshot keys above, plus checks on present v7 budgets and fluids |
| WatchModel recent buttons | `GET /fuel/recent`: RecentPage | `compat57Recent`; optional `items`, each requiring `key`, `item`, `last_eaten_at` |
| WatchModel most repeated buttons | `GET /fuel/frequent`: local Page and FrequentMeal | `compat57Frequent`; `items`, each requiring `key`, `times`, `last_eaten_at`, `items` of RecentItem |
| WatchModel chat | `GET /fuel/feed`: FeedPage | `compat57Feed`; `items`, each requiring `id`, `at`, `role`, with present items and blocks checked |
| WatchOutbox quick actions, voice/text and repeat | `POST /fuel/log`, `/fuel/relog`: LogResponse | `compat57Log`; `status`, `entry_id`, `intent`, `photo_ids`, `items`, `blocks`, `snapshot`, including 202 |
| WatchOutbox accepted-operation polling | `GET /fuel/entry/{id}`: EntryResponse | `compat57Entry`; `status`, `entry_id`, `items`, `blocks`, `snapshot`, including pending |
| FuelClient errors in all watch calls | APIErrorBody | `compat57Error`; `error.code`, `error.message`, `error.retryable` |

### Local watch cache and phone transfer

These formats are encoded by the app, not returned by fueld. They are documented
and exercised by `compat57WatchCache` and `watch-cache.json` without imposing local
keys on any HTTP response. The fixture groups four separate keychain entries into
one test object; SharedStore does not store that wrapper object.

| Decoder | Required keys | Optional keys |
| --- | --- | --- |
| WatchConfig in WatchSync.swift | `url`, `token`: string | `generation`: integer, defaults to 0 |
| WatchVault.Stamped<T> | `generation`: integer; `value`: T | None |
| FaceSnapshot in WatchFace.swift | `date`, `asOf`: string; `revision`: integer; `budgets`: array of FaceBudget | `fluidsMl`: number |
| FaceBudget | `key`, `unit`, `kind`: string; `consumed`: number | `target`, `paceTargetNow`: number |
| Stamped snapshot value | FaceSnapshot object | As above |
| Stamped recent value | Array of RecentItem | Same item fields as the server read |
| Stamped frequent value | Array of FrequentMeal | Same meal/item fields as the server read |

Local FaceSnapshot uses `asOf`, `fluidsMl`, and `paceTargetNow`, unlike the server's
snake_case keys. WatchPayload is a WatchConnectivity dictionary, not JSON or a
Decodable type: `url`, `token`, `status` are optional strings, `gen` is an optional
integer, and `snapshot` is optional Data holding encoded FaceSnapshot. Its encoder
also sends `v=2`; the receiver does not require or inspect `v`. The Go fixture
checks the decoded snapshot shape, not Data transport or WatchConnectivity.

## Decoder audit completeness after the fix round

The audit searched `Decodable`, `init(from`, `decode(` and `Codable` in FuelCore,
Watch and WatchShared, then traced FuelClient calls and the complication refresh.
Including Codable matters because Swift synthesizes many response decoders without
an explicit Decodable declaration. Every server JSON response root decoded by
these clients now has a guard table and real-handler coverage. The remaining
uncovered decoded response parts are:

| Response part or alternate shape | Types | Reason it is outside the executable guard |
| --- | --- | --- |
| Snapshot's remaining optional v7 cards and Budget metadata | SnapshotV7 `day_class`, `budget_score`, `budget_next_action`; Budget `provisional`, `basis`, `info`; Lever, Coffee, Energy, Calibration, Calibration.Candidate, SnapshotStrength, SnapshotStrength.WeekSets | Each v7 part catches decode failures. This round adds the watch's budgets and SnapshotContext.Amount; the other cards remain documented optional presentation data |
| Week calendar metadata and strength card | WeekDay, WeekStrength, StrengthPeriod, StrengthDay, StrengthVariable; optional WeekBudget and DayCell members; WeekPage `missing` | Swift catches these failures and can omit calendar details or the strength card. Required period, budget and cell paths remain guarded |
| Record list clinician instructions and symptom rules | Instruction, RecordsPage.Rule, RecordsPage.Rules; `info` | RecordsPage catches failures. RecordResponse.review now checks Instruction when present, but that does not guard the separate clinician list shapes |
| Recalibration badges and details on item, entry and day | Recalibration, RecalValues and recursive suggestions/items | Their custom decoders default unreadable values. The revert HTTP response is guarded, but these optional nested values are not |
| Item lever contents in items, dishes and day rows | ItemLevers | Its numeric dictionary and brew method decode leniently. The item/dish object boundary is checked; individual lever values and day-row levers are not |
| Day row optional data beyond dish association | DayRow metadata, amounts, MacroValues, photos, actions and recalibration | Required `row_key` and `item` and present dish associations are checked. Other optional values are documented, but the guard does not yet test their types; some malformed present values can fail the whole DayPage |
| Recent item optional portion, photo, source, kind and intake fields | RecentItem | The guard checks identity, time, times, nested macros and dish association. Other optional members remain outside it; malformed present values can fail RecentPage or FrequentMeal |
| Alternate day `rows` and bare recent array | DayPage, RecentPage | The app accepts these fallbacks; the current server returns day `items` and the recent object wrapper |

Other decoded data is not a server response: LogRequest, SpreadChange, FixAmount,
RecordRequest, StepsDay, MutationRequest, OutboxEntry, RecordOp, WatchOp, the saved
open feed turns (SlowTurn.Saved), their queue enums, and MockFuelServer's request
bodies. LaunchCache rereads Snapshot, RecentItem and FeedPage from local storage;
it adds no wire response type. WatchConfig, Stamped, FaceSnapshot and FaceBudget
have the local shape checks above, but Swift encoding, keychain I/O, queue replay,
generation rejection and WatchPayload's Data envelope are not executed in Go.
PaceMark and ChatIntent are local enums, not additional response objects.

`POST /fuel/steps` ignores a successful body; `GET /fuel/photo/{id}` returns bytes.
Neither has a decoded JSON success response to guard. Their non-2xx answers use
the shared APIErrorBody shape.

## Scope and findings

The guard exercises populated log, fix, fraction, undo, relog, spread tap/apply,
entry, snapshot, day, week, feed, recent, frequent, spread list/detail and all three
record lists in both storage modes. Separate in-process scenarios exercise pending
log/entry/mutation responses and recalibration revert. Required-path table tests
exercise each rule even when a live array or optional branch is empty. Checker
cases cover absent/null/wrong types, nested arrays, dictionaries and tagged blocks.

No required key was missing from the exercised current responses. Server code was
not changed. Decoder requirements differ from stronger wire-contract requirements:
for example latency and many nutrient fields are optional in Swift, and successful
day/recent decoding can produce an empty screen. Those differences are recorded
above rather than silently promoting optional keys to mandatory ones.

This is a Go shape guard, not execution of Swift JSONDecoder. It does not guarantee
visual equivalence, nutrient semantics, every optional screen field, enum meaning,
date parsing, arbitrary integer precision, every failure path, or future Swift
source changes. Preserve the optional screen data as well as the fatal decoding
requirements when extending the server. The only client-side alternate root shape
not represented by a map table is the accepted bare recent array; the current
server's object response remains the guarded format.
