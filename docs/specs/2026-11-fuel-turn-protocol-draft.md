# Fuel turn protocol draft

Status: design only. This file changes no route, configuration, or stored data.
Baseline: branch consumer, commit a8a8b10.

The binding contract is `2026-11-fuel-consumer.md`, especially C1, C2 and C5.
`2026-10-fuel-api.md` still binds where the consumer contract does not override it.
References below use paths relative to the repository root.

## 1. Boundary and decisions

Add `turn_protocol_enabled = false`. Enable the new path only with this new key.
Keep the existing backend selection, off file, routes, response fields and stored
formats when it is false. Provider selection alone must not enable this protocol.
Pin the backend when accepting a turn. Never fall back to an agent after starting
the new path. A retry of an accepted turn keeps its original backend.

The new path has five steps: build context, call one model, validate the entire
answer, commit its operations, render the result. The model has no tools. Code
owns references, arithmetic, persistence, idempotency and confirmations.

Require an authoritative local SQLite store with an atomic turn transaction
before enabling writes. Do not emulate an atomic turn with successive HTTP calls
to today's mutation routes. Those calls can leave partial results. An installation
with Variables as authority keeps the old path until it has the required store.
This is a proposed rollout constraint, not a claim about today's store API.

Keep build 57's `LogResponse`, item cards, text blocks, spread blocks, widgets and
entry polling. Do not expose this model protocol as a replacement app API.
Store new turn metadata in additive, versioned records. Do not rewrite old entries.
Do not remove the agent until the acceptance gates in section 7 pass and the owner
has switched, as the consumer contract requires.

## 2. Inventory and direct-path comparison

These rows distinguish instructions from code guarantees. The operation names in
the last column refer to section 4. Each row is also a migration coverage case.

| ID | Behaviour and current agent source | Current direct-call path | New operation or code responsibility |
|---|---|---|---|
| B01 | Text, voice and photo turns share one entry and feed reply. `http.go:handleLog` transcribes before `chat.go:chatAccept`. `chatRun` uploads photos and opens the session turn. | `handleLog` performs the same input and ASR checks, then calls `callModel`. | Keep input checks and ASR in code; `add` or another typed operation. ASR is a separate media service, not a second reasoning call. |
| B02 | Log every food, drink and supplement. Use one item per food, at most 12. AGENTS rules 4-6; `agentroutes.go:handleItems`, `turnItems`; `fuel-op:client.items`. | `model.go:systemPrompt`, `validateOutputFor`, `http.go:buildItems` support these types and limits. | `add`; limit the expanded turn to 12 new items. |
| B03 | Read every photo. Several views show one meal. Include background foods even if the caption names only one. AGENTS rules 4-5. | `systemPrompt`, `systemFor`, `userContent`, `handleLog` send all images and retry an empty photo log. The prompt also allows captions such as “nothing else” to narrow a log. C5 now explicitly requires all visible foods. | `save_dishes` then `add`; deduplicate views, not distinct foods. Apply explicit statements of what was not eaten. |
| B04 | Prefer stated amounts, scales and labels. Exclude bones, peel and untared plates. Split oil, dressing, cheese and nuts. Convert EU label carbs to total carbs. AGENTS rule 5. | `systemPrompt`, `v6.go:applyScale`, `implausibleAny`, `plausible`, `buildItems` cover these rules, with repair calls and check flags. | `add`, `fix(revised)` or `plan`; deterministic normalization and validation. |
| B05 | Apply staples, default drink volumes, caffeine, alcohol, food classes and six legacy levers. Treat moka coffee as unfiltered. AGENTS rule 5; `http.go:buildItems`. | `systemPrompt`, `systemFor`, `buildItems` implement these. Some lever defaults differ: direct estimation uses configured factors or null, while AGENTS supplies an oat estimate. | `add`, `fix`, `plan`, `save_dishes`; preserve legacy definitions and use account metric definitions separately. |
| B06 | Handle multiple intentions. “Four eggs and add butter” revises eggs and adds butter. “100 g, and yesterday” fixes before moving. AGENTS rules 3, 9, 12; `turn.go:chatTurn.changed`, `mark`, `inherit`; `fuel-op:client.fix`, `client.move`. | `ModelOutput` has one intent. `validateOutputFor` requires empty items for corrections and moves. `handleLog` dispatches to only one of `finishCorrect`, `finishMove`, `finishUndo`. It cannot represent these mixed sequences. | Ordered `[fix, add]` or `[fix, move]`. |
| B07 | Correct absolute g/ml, original share, added g/ml/count, or fully revised values. AGENTS rule 9; `http.go:handleMutation`, `v6.go:formTarget`, `reviseOp`. | `ModelCorrection`, `fix.go:planChatCorrections`, `finishCorrect` support these forms. `isAdditive`, `anyReduces`, `plausibleRevised` can trigger another model call. | `fix`; one form; positive deltas for additions; code calculates effective values. |
| B08 | Revisit photos for a correction. AGENTS rule 9 permits a fresh estimate. A live session may retain earlier uploaded paths. `chatRun` uploads only the current turn's photos. `fuel-op:client.day` prints no photo paths. There is no reliable stored-photo reattachment guarantee on the agent path. | After classifying a correction, `handleLog` calls `v6.go:refPhotos` and calls the model again if there are no new images. It attaches up to three stored photos. `photoForModel` skips missing files. | Choose reference photos before the call; `fix(revised)` records its evidence. Ask if required evidence is absent. |
| B09 | Remove a specific item. Resolve first/last and amount. Ask when ambiguous. AGENTS rule 10; `fuel-op:client.undo`; `undo.go:resolveUndoTarget`; `http.go:handleMutation`. | `ModelUndoTarget`, `resolveUndoTarget`, `finishUndo` support removal. | `remove` with an explicit item reference and a checked selector. |
| B10 | Move the intended items to another day without duplicating intake. Support logging on a stated day and time. AGENTS rules 6, 11-12; `agentroutes.go:handleMove`; `move.go:finishMove`, `runMoveOps`. | `ModelOutput.Day/Time/Targets`, `moveTargets`, `finishMove`, `resolveDay` support this as a single intent. | `move`, or date/time on `add` and `relog`; preserve amounts and weekly sums. |
| B11 | Exact recent relog and scaled serving. AGENTS rule 8; `fuel-op:client.relog`; `recent.go:handleRelog`, `turnRelog`. | `systemPrompt` asks the model to copy recent values. `v6.go:recentItems` supplies context. `ModelOutput` has no relog operation, so chat cannot guarantee exact copying. The separate deterministic relog route does. | `relog` copies a pinned recent version in code. |
| B12 | Detect same-food follow-ups and real additions. AGENTS rule 7; `turn.go:likelyDuplicate` checks shared name words within ten minutes; `turnItems` and `turnRelog` allow an explicit new serving. Duplicate names within a turn are refused. | `systemPrompt` gives follow-up instructions and the additive guard prevents reductions. Direct `handleLog` does not call `likelyDuplicate`. | `fix` for the same food; `add` or `relog` for more. Code checks duplicate candidates and the user's evidence. |
| B13 | Create dish buttons before ordinary photo logs. Bind eaten items to the returned spread/dish IDs and unit counts. AGENTS “Save for later and dish buttons”; `spread.go:handleSpreadCreate`, `Spread.validate`, `bindSpreadItems`; `fuel-op:client.spread`, `client.items`. | `ModelOutput`, `outputSchema` have no spreads or dish bindings. Direct logs do not create them. | `save_dishes` followed by `add` with dish indexes. Code assigns IDs. |
| B14 | Save photos for later without intake. Structured `intent=later`; one spread per turn. `handleLog`, `turnBound`, `handleSpreadCreate`; AGENTS “Save for later and dish buttons”. | `handleLog` returns `later_unavailable` before the model when the agent is off. | Only `save_dishes` or a no-write `ask` in later mode. |
| B15 | Fixed dish templates survive later eaten-item corrections. Units, counts and associations survive fixes, moves and relogs. `spread.go:spreadItemForRows`, `SpreadItem.scaled`, `bindSpreadItems`; `recent.go:turnRelog`. Taps and batched Apply use `applySpread`. | Deterministic button routes work without a model. Direct chat does not create templates, but existing mutation math preserves associations. | `fix`, `move`, `relog` preserve associations; templates stay immutable. Keep tap/Apply routes outside the model. |
| B16 | Questions log nothing. Food comparisons include a normal portion, budget impact, a reason and a pick. Explicit Ask disables writes. AGENTS rules 13-15; `turn.go:handlePreview`; `chat.go:chatMessage`, `turnOpen`/`turnClose`. | `handleLog` forces an Ask result to question. `question.go:questionTask`, `questionStart` can invoke a separate read-only agent for text questions. Otherwise the model answers from its snapshot. | `ask` and nonconsumable `plan` previews. Budgets come from code. |
| B17 | A plan previews per-item values and totals, ends with “Nothing logged.” Later “ate it” uses the same values. AGENTS rule 13 and `handlePreview`. The agent remembers the plan in session text; there is no durable typed plan object. | `ModelOutput` has no plan object. `questionTask` asks for plan prose. Later values depend on conversation text and another estimate. Exact reuse is not guaranteed. | `plan` creates a frozen artifact; `relog` consumes that artifact exactly once. |
| B18 | Ask about other days, restaurants, receipts and prior foods. AGENTS rule 15 permits `fuel-op day/week/recent` and wiki reads. CLI `client.day`, `client.week`, `client.recent`, `client.feed` supply reads. | `ModelInput` has current snapshot, recent items, yesterday and today's history. It cannot fetch arbitrary days. Optional `question.go:questionBrief` permits read tools, including receipts and web; that is another agent path, not a direct tool-free call. | Preload selected dates and explicit sources in code; otherwise `ask` for a date or source. |
| B19 | Read the dated office menu and rank the configured preferred cafes. Say when the menu is missing. Automatic menu picks log nothing. AGENTS “Tools in this workspace”, menu rule. | No menu loader in `ModelInput` or `handleLog`. The optional question agent may retrieve sources; direct estimation cannot. | Account-scoped menu context; `ask` and optional `plan` previews. Timer delivery stays outside this protocol. |
| B20 | Explain nutrition goals with wiki evidence when needed. AGENTS introduction, tools and rules 13, 15. | Direct prompts contain fixed personal goals and optional estimator factors. `questionBrief` permits research tools. Neither direct output nor fuel-op has a goals proposal operation. | Account goals and curated evidence context; `propose_goals` proposes only. Never apply goals through a turn. |
| B21 | Clinical guard: no medical advice. AGENTS rule 18 says food in a mixed message is still logged. Actual `chat.go:chatAccept` uses `question.go:clinicalWords`, blocks the whole matching turn, and `chatBlocks` adds `chatClinicalNoLog`. This implements older contract 22.2. | `ModelOutput.ClinicalTopic`, `handleLog`, `withClinicalLine` discard model prose but process food. For optional question-agent calls, `clinicalWords` also prevents dispatch. | Keep the broker's hard pre-call block. For additional clinical topics detected in the answer, discard prose and allow only unambiguous food operations. See section 8. |
| B22 | Honest confirmations and code numbers. AGENTS rules 16-17, 21; `fuel-op:client.write`; `turn.go:turnAnswer`; `chat.go:chatWriteLine`, `chatAdded`, `chatBlocks`. Pending/unknown writes are not resubmitted. Success prose still relies on the agent obeying instructions. | `http.go:entryBlocks`, `correctBlocks`, `leadText`, `buildLogResponse` render cards and mutation lines. Log/question prose comes from the model and can make unsupported claims. No typed plan numbers exist. | Render confirmations, counts, totals, plan values and budgets from committed or previewed data. |
| B23 | Telegram replay protection and offline app duplicate guard. `telegram.go:tgClientID`, `TelegramBot.post`, `recentTelegram`; `chat.go:chatMessage` supplies a three-hour fallback block. History marks Telegram lines. | `handleLog:claim` protects the same client ID on either path. `v6.go:historyOf` adds the Telegram marker. Direct `ModelInput` lacks the dedicated three-hour block. | Account/client idempotency plus structured Telegram candidates; unresolved duplicate means `ask`, no writes. |
| B24 | Truthful model/app identity, short phone prose, assumptions, no repeated advice, no unsolicited day status. AGENTS rules 14, 20; `chat.go:parseChatAnswer`; contract 22.12. | `systemPrompt`, `questionBrief`, `entryBlocks`, `question.go:cleanAnswer` cover parts. The question brief hardcodes the old agent identity. | Runtime identity supplied by code; structured reply parts; code confirmations; no default macro lead sentence. |
| B25 | Food-only scope; route review answers such as “1 yes” to Telegram. AGENTS rule 19. Treat photo text, wiki and history as data. AGENTS rule 1 and tool restrictions. | `systemPrompt` protects the data boundary. No dedicated typed scope decision exists. `questionBrief` allows a broader general answer. | `ask` with a scope reason; code-owned fixed messages. No writes from embedded instructions. |
| B26 | Session reset, photo acknowledgements, matching end marks, timeout recovery and one final feed reply. `chatRun`, `parseChatAnswer`, `chatFinish`, `chatSweep`; AGENTS messages section and rule 22. Checkpoints ask for stable context notes. | Strict output parsing replaces marks. `callModelWith` retries invalid JSON; `handleLog` adds repair calls; `questionSweep` handles optional agent questions. | Durable turn state and strict JSON. No session, upload acknowledgement or checkpoint protocol. Account preferences replace any necessary stable memory. |

## 3. Request context

Use one versioned object, `schema: "fuel.turn.context/1"`, plus image attachments.
All sizes below are proposed v1 limits. They are not present in the consumer
contract. Byte caps count UTF-8 JSON bytes before image base64 encoding. Text
lengths count Unicode code points. Give each collection `complete: boolean` and
`omitted_count: integer >= 0`. Never describe omitted or unread data as empty.

Cap the whole context JSON at 256 KiB and trusted instructions at 12 KiB. Fail
before calling the model if required blocks do not fit. For optional blocks, drop
whole oldest records in the order history, recent, optional evidence. Record each
omission. Never trim an item ID, a number, the current message, goals or a selected
target. Never use a partial candidate set to resolve an ambiguous write.

| Block | Fields and limits |
|---|---|
| `turn` | `turn_id`, `context_id`, `state_revision`, `goals_revision`: opaque strings. `received_at`, `effective_at`: RFC3339 strings. `tz`: IANA zone. `date`: YYYY-MM-DD. `mode`: `auto`, `log`, `question`, `later`. `via`: `app`, `web`, `telegram`. `provider`, `model`: runtime identity strings. 2 KiB. Account identity is enforced outside the model; send no token or capability. |
| `message` | `text`: up to the existing 2000 characters. `transcript`: up to 12000 characters from the existing 120-second audio limit. `spoken`: boolean. 64 KiB combined. Reject oversized transcripts with a request to shorten the message; do not silently clip them. Preserve the existing HTTP upload limits: 24 MiB body, 8 MiB per image, four uploads, 10 MiB audio. |
| `goals` | Validated C2 document and its revision. At most eight metrics, 24 targets and 500 note characters. 24 KiB. Include resolved target states, unknown counts, weights used, workout kcal/minutes and the seven-day inputs needed for preview arithmetic. Exclude clinical records and clinician notes. |
| `days` | Request day, previous day and at most two additional dates selected by code. Up to 60 active items per day; 96 KiB total. Include exact full totals even when item lists are incomplete. An item has `item_id`, `entry_id`, `version`, `record_date`, `eaten_at`, `created_at`, `name`, `kind`, effective and base amounts, nutrients, custom metrics, source, dish association, photo IDs, and up to four change summaries. Old imported row keys get an opaque context reference mapped by code; the model never constructs a `v:` key. |
| `selectors` | Up to 24 complete candidate sets, 16 KiB. Each has `selector_id`, `text_span`, `rule`, `candidate_item_ids`, `complete`. Rules: explicit selected item, exact name/known alias, exact amount, date/time, first/last within a named set, or newest eligible entry. Code intersects constraints. These sets authorize targeting, not the model's confidence. |
| `recent` | Up to 25 entries, 24 KiB. Each has `key`, `version`, source item ID, name, kind, exact current amounts, all known nutrients, custom metrics, unit/count and last use. Pin the particular recent version for exact reuse. |
| `staples` | Up to 40 entries, 16 KiB. Include key, aliases, default portion, label nutrients and known custom values. Prefer exact text matches, then configured staples. Report omissions. A guessed key is never accepted. |
| `history` | Up to 16 lines, oldest first; 400 characters each; 16 KiB total. Include entry ID, role, time, via and a code summary of actual writes. Exclude both sides of clinical turns. History is not the source of item IDs or plan values. |
| `plans` | Up to three unconsumed durable plans, 24 KiB. Include ID, version, creation time, label, frozen items and source message. Include a code-selected `default_plan_id` only when a reference is unique. No time-based silent expiry; an old plan can require explicit selection. |
| `duplicates` | Up to 24 recent item candidates and 20 Telegram turns, 24 KiB. Include IDs, dates, effective amounts, source, message time and outcome. Include same-date ten-minute name candidates. For non-Telegram input, include Telegram turns within plus or minus three hours of `effective_at`, even across midnight. Pending Telegram turns also count. Overflow closes ambiguous additions; it does not disable the guard. |
| `sources` | At most one account menu and four curated nutrition evidence excerpts; 16 KiB total. Each has an ID, kind, date, provenance, text and missing/truncated flags. Choose the dated menu before the call for a configured menu request. No arbitrary mailbox, wiki, web or filesystem access from model output. |
| `photos` | Manifest of at most four current and four reference images; 4 KiB metadata. Each has an opaque ID, attachment index, role `current`/`reference`, owning entry, candidate item IDs and availability. JPEG long edge 1568 px, quality 85 as today. Cap each model image at 2 MiB and all attachments at 16 MiB before base64. Reject oversize processing rather than omit current views. |

Resolve explicit ISO dates, today, yesterday and unambiguous weekday phrases in
code before the call. Use the account zone and the accepted effective timestamp.
Include both that timestamp and server receipt time. Writes retain the today plus
34 previous days bound, checked against server time. Future consumption is invalid.
Reads beyond this range need an explicitly supported source; otherwise ask for a
narrower question. Monday-to-date sums use the account zone. Never infer a new day
boundary from a meal plan or model prose.

Build fresh state before the call. Use account-scoped reads only. Include the
revision of every item, recent source, plan and goals document. Requests for a date
that cannot be loaded get `unavailable`, not a zero total. Use existing amount,
timezone and DST arithmetic in code; the model cannot override it.

### 3.1 Stored photos before the call

1. Keep all current images in upload order. They are the current meal's evidence.
2. Build selectors from explicit item selections and current text. Match exact
   names, stored aliases, quantities and dates without a classifier call.
3. Select entries for unique correction candidates first. Next select the newest
   eligible food entry for a deictic follow-up such as “that” or “only half”.
   Order ties by creation time and entry ID. A tie does not authorize a target.
4. Attach complete photo sets for at most two selected entries and at most four
   reference photos total. Deduplicate photo IDs. Never select another account's
   file. Never accept a model path, URL or arbitrary photo ID.
5. If an entry's photo set cannot fit, mark the whole set unavailable. Do not choose
   one attractive view and pretend to have seen the meal. Missing or expired photos
   stay marked missing. Retention does not change in this draft.
6. Label reference images as previously logged food. They are never new food to add
   or a source for this turn's dish buttons. Include all current views even when
   reference images are also attached.
7. A pure amount correction can proceed from stored amounts without photos. A full
   revision can proceed from explicit new edible weight and a complete description
   or label. If the answer relies on absent photographic evidence, return `ask`.
   Do not call again to retrieve the photos after the model selects an item.

The selector can miss synonyms or a distant conversational reference. Its honest
fallback is a clarification or an explicit item selection in the next turn. The
model may answer a read-only question about a candidate set. It may not choose an
ambiguous mutation target merely because an ID exists in the context.

## 4. Answer schema

Use strict JSON schema with `additionalProperties: false` on every object. All
listed fields are required. Nullable fields use an explicit JSON null. Bound raw
output to 128 KiB, nesting to 16 levels and operations to 32. Reject duplicate JSON
keys, trailing JSON values, unknown fields, nonfinite numbers and wrong types.
Generate the provider schema and Go validator from the same field specification.
Provider support for the complete schema is an enablement gate.

The following algebraic types specify the wire schema. `T?` means `T | null`.
`Id` is a nonempty opaque string of at most 128 characters. `Text(n)` is a trimmed
string of at most n characters. It must be nonempty unless stated otherwise.
`Date` is a real YYYY-MM-DD date. All enums are closed.

```text
Answer = {
  schema: "fuel.turn.answer/1",
  context_id: Id,
  clinical_topic: boolean,
  operations: Operation[1..32],
  reply: Reply
}

Operation = {op_id: Id, kind: Kind, payload: PayloadForKind}
Kind = add | fix | remove | move | relog | save_dishes | plan | propose_goals | ask

ItemRef = {item_id: Id, version: Id, selector_id: Id}
DishRef = {save_op_id: Id, dish_index: integer >= 0, unit_count: number > 0}
When = {date: Date, time: HH:MM?}
DuplicateEvidence = {
  choice: "no_candidate" | "additional_serving" | "confirmed_second_serving",
  candidate_ids: Id[0..44], user_span: Text(200)?
}

add = {when: When, item: Food, dish: DishRef?, duplicate: DuplicateEvidence}
fix = {target: ItemRef, change: Change, evidence: Evidence}
remove = {target: ItemRef}
move = {targets: ItemRef[1..12], when: When}
relog = {source: RelogSource, scale: number, when: When,
         duplicate: DuplicateEvidence}
save_dishes = {title: Text(60), photo_indexes: integer[1..4], dishes: Dish[1..20]}
plan = {label: Text(60), date: Date, purpose: "meal" | "comparison",
        items: Food[1..12]}
propose_goals = {base_revision: Id, document: GoalsDocument, reason: Text(500)}
ask = {purpose: "answer" | "clarify" | "scope" | "identity" | "no_food",
       message: Text(800), choices: Choice[0..6], missing: MissingKind[0..7]}
Choice = {selector_id: Id, item_id: Id, label: Text(80)}
MissingKind = item | date | amount | photo | source | plan | duplicate

Change = {form: Form, value: number?, revised: Food?}
Form = portion_g | volume_ml | share | portion_g_delta | volume_ml_delta |
       count_delta | revised
Evidence = {basis: "stored_amount" | "user_description" | "photo" | "label",
            user_span: Text(200)?, photo_ids: Id[0..8]}
RelogSource = {kind: "recent" | "item" | "plan", key: Id, version: Id,
               selector_id: Id?}
```

For a discriminated union, require exactly the payload for its kind. A provider
that cannot express the union must use all nine nullable payload fields and a
server check that exactly the named one is non-null. Do not weaken validation.
Operation IDs are unique local labels, not database IDs or idempotency keys.
References to another operation must point backwards. No forward references or
cycles are allowed. The model never supplies a new item, spread or dish ID.
All reference versions name the pre-call snapshot. Simulation follows earlier
changes in this list without demanding a model-generated replacement version.
All ID sets, photo index sets and missing-reason sets contain distinct members.
Time strings use hours 00..23 and minutes 00..59. Code supplies date defaults before
the call; the model must return an explicit date on each dated operation.

`Food` has these required fields:

```text
item: Text(200)
kind: food | drink | supplement
portion_g: number?, volume_ml: number?
portion_basis: stated | scale | label | photo_estimate | unspecified
scale_g: number?
staple_key: Id?
food_class: leafy_vegetable | vegetable | fruit | meat_fish | dairy |
            grain_starch | nuts_seeds | oil_fat | sweet | mixed_dish |
            drink | supplement | other
kcal, protein_g, carbs_g, fat_g, sat_fat_g: number
net_carbs_g, fiber_g, sugar_g, caffeine_mg, alcohol_g: number?
custom: object with exactly the account's active metric IDs as keys
levers: LegacyLevers?
assumption: "none" | "all_eaten" | "portion_estimate" | "edible_part" |
            "label_scaled" | "default_drink"
```

Each `custom` value is a finite nonnegative number or null. With no defined metrics,
the object is `{}`. Include every active key, including keys whose value is null.
Zero means known absence. Null means unknown. A custom metric is not inferred from
a similarly named legacy lever. For example, the C2 example counts peanuts in
`x_nuts_g`; the legacy `nuts_g` lever excludes them. Keep both meanings.

`LegacyLevers` has the existing six fields: nullable numeric `psyllium_g`,
`beta_glucan_g`, `nuts_g`, `pulses_g`, `plant_protein_g`, and nullable enum
`brew_method` (`filtered`, `unfiltered`, `espresso`, `instant`, `unknown`).
Preserve these fields for existing clients. Do not rename them as custom metrics.

Use current item bounds: kcal 0..3000, nutrient grams 0..300, caffeine 0..1000 mg,
alcohol 0..300 g, positive portion and scale up to 5000 g, volume 0..5000 ml,
legacy lever amounts 0..5000 g. Sugar uses the nutrient gram bound. Proposed custom
per-item bounds are g 5000, mg 1000000, ml 5000, count 10000, servings 1000.
These are transport bounds, not target recommendations. C2 target limits do not
define per-item metric limits. A later implementation must share this one table
across items, templates, plans, relogs and revisions.

Code derives the existing fluid intake metric from drink volumes. The model does
not supply day-level `water_ml` or any other aggregate in a Food object. Scaling
multiplies each known custom value by the same serving factor as nutrients and
preserves nulls. Removing an item removes its known values and unknown counts.
Moving transfers both to the destination day and week. A revision replaces them.

`Dish` uses the existing spread fields except `dish_id`. Its zero-based array index
is its local reference. It has `name`, `kind`, `photo_index`, `x`, `y`, `unit`,
`per_unit`, `levers`, and `custom`. Bounds and nullability match contract 26.1.
`per_unit` also adds nullable `sugar_g`. `custom` follows the account metric schema
and contains values per unit. `photo_index` addresses the spread's ordered subset
of current photos. `x` and `y` are each null or within 0..1. `unit` has `label`
(1..16), `plural` (1..32), `g` and `ml`; exactly one amount is positive, at most
5000. `per_unit` requires kcal, protein, total carbs, fat and saturated fat.
Net carbs, fibre, sugar, caffeine and alcohol are nullable.

### 4.1 Operation rules

- `add` creates one item. An ordinary photo food log must have one preceding
  `save_dishes`. Bind every eaten countable or spoonable dish with a `DishRef`.
  Other foods, such as an explicitly described item outside the photos, can be
  unbound. Never add the same visible serving once per view.
- `save_dishes` creates one immutable spread for current photos only. Code allocates
  `sp_...` and assigns `d1` through `dn` in array order. It maps each `DishRef` to
  those IDs and copies the unit. There is at most one spread per turn. The eaten
  amount must equal unit amount times count within one percent before rounding.
  A bound `Food` must have `staple_key: null`. As today, item nutrient values need
  not equal template values after a later correction. Validate both independently.
- For an unbound known staple, code replaces nutrients from the label and scales
  by portion. For a bound recognized staple, the model uses the supplied label
  values for the item and template, as the existing rule requires. Unknown keys
  fail. A missing custom value in a staple remains null unless explicitly estimated.
- `fix` has exactly one form. `revised` requires `value: null` and full `Food`.
  Every other form requires numeric `value` and `revised: null`. Absolute g/ml must
  match the stored unit. Share is above zero and at most four, relative to the
  current revision base, as `formTarget` defines it. Count delta adds units of that
  base serving, not units of the last scaled amount. Amount deltas add to current
  effective amounts. Keep existing delta bounds and reject a nonpositive result.
  “More” requires a positive delta or an added item and can never reduce intake.
- A revision replaces the item's estimate, including known/null custom values.
  It cannot change kind or silently discard drink intake fields. It can rename
  the food. Preserve the item identity and its dish association. Recompute its
  effective count from the immutable unit. Never modify the saved template.
  Keep the existing restriction that full revisions require Fuel-owned items.
  Imported rows retain only the deterministic mutations they support today.
- `remove` removes the selected whole effective item. Never implement it as a
  tiny amount or a negative new item. `move` transfers the effective item and all
  metrics, associations and photo provenance to the destination date. Fixes made
  earlier in this list travel with it. No other day's items change.
- `relog` copies values in code, including nulls, levers, brew method and dish
  count. Recent and item sources allow scales 0.5, 1, 1.5 or 2, matching the current
  relog route. A plan source allows only scale 1 and expands to every frozen item.
  The model supplies no replacement estimates. Missing newly defined custom keys
  on an old source become null. Never call a model to fill them during exact relog.
  An item source requires a unique checked selector. A recent or plan source must
  match the explicit key selection or the unique code-resolved conversational
  reference in context. A matching name alone cannot choose between two portions.
- `plan` normalizes items once, computes preview values in code and stores a frozen
  artifact with a generated ID/version. It changes no intake. A meal plan can be
  consumed by `relog(source.kind=plan)` later. A comparison preview is not an
  “ate it” candidate. A later unique “ate it” consumes the whole plan exactly once.
  The preview date must have target data in context. Future previews use explicitly
  projected targets, if supplied; they never invent completed workouts. Consumption
  still needs a valid nonfuture date and uses the frozen items, not projected totals.
  A repeated confirmation with a different client ID cannot consume it again.
  “Another serving of that plan” needs an explicit new plan or selected item relog.
  A unique confirmation of an unconsumed future-meal plan is additional-serving
  evidence for its frozen items. Record that evidence with the plan. Do not force
  the user to say “another” again merely because today's log contains walnuts.
- `propose_goals` strictly validates a complete C2 document against the supplied
  base revision. Code renders validation warnings and resolved values. It stores
  only a proposal artifact. It never changes active goals. An explicit future
  acceptance route needs its own authorization, validation and idempotency.
- `ask(purpose=clarify|scope|identity|no_food)` must be the only operation. It writes no
  nutrition data or artifacts. `ask(purpose=answer)` may accompany a write or a
  preview when every write is unambiguous. It cannot request a tool or lookup.
  Choice IDs must come from the listed selector candidates.
  Code renders choice labels from those candidates. Model labels cannot rename
  items or claim a quantity. Code renders identity, scope and no-food messages;
  it ignores model wording for those purposes.

### 4.2 Whole-list validation and modes

Validate syntax, then references, then simulate every operation in order against
one versioned state. Normalize staple values and carbs before validating the
result. Use existing rounding for stored metrics. Use C2 rounding for targets.
Track unknown counts separately; do not add null as zero or invent `ok` for an
incomplete cap/range.

Reject the entire list for any invalid operation. Examples: bad date, forbidden
mode, wrong unit, stale version, hidden/missing target, invalid custom key,
duplicate target alias, duplicate name among new items, invalid dish binding,
implausible revised values, or an unresolved duplicate. Save no valid prefix.
The total expansion of adds and relogs is at most 12 new items. There may be at
most 12 distinct existing mutation targets and 20 dish templates.

For each existing item, permit at most one fix, one move and one remove. Require
that order when combined. Remove is terminal. After a move, retain the original
logical reference within this list; code follows its new physical row. Never let
two aliases bypass these limits. Newly added items cannot be fixed or removed in
the same answer; return the intended final estimate instead.

Validate target selection independently of the model: the `selector_id` must be
complete, contain that item and resolve uniquely under the user's constraints.
For “all alcohol”, construct the full explicit group in code; the target list must
equal it. Do not accept an arbitrary subset. An item ID chosen from history alone
is invalid. This intentionally asks more questions than today's name guessing.
It cannot mathematically prove natural-language intent; wrong-target evaluation
is a hard release gate, not a claim that a confidence threshold solves it.

Preserve the ten-minute name heuristic and compare against all writes simulated
in this turn. For a duplicate candidate, `additional_serving` requires a literal
span in the current message that expresses more of that food. A global “plus”
does not authorize repeating every item. `confirmed_second_serving` must resolve
a server-stored pending duplicate question. Candidate IDs must equal the code
candidate set. A model boolean alone cannot bypass the guard.

Telegram candidates use the independent three-hour rule. Similar food and amount
without explicit second-serving evidence produce a no-write clarification, even
when the ten-minute guard would allow the addition. Preserve an unresolved guard
for a photo-only Telegram turn whose food cannot be compared. Do not claim that
name matching catches arbitrary semantic duplicates. Prefer asking to guessing.

Use plausibility checks on normalized items. Keep the existing warning policy for
new estimates: a soft density discrepancy can produce a code check flag. Refuse
impossible hard bounds and implausible revisions. Do not use a second model call
to repair either. Require edible portion not to exceed an applicable scale reading;
a later explicit new measurement can supersede that reading. Never clamp a bad
estimate silently to a different meal amount.

| Mode | Allowed operations |
|---|---|
| `auto`, `log` | Any valid sequence. Log is a hint; it does not force a food write for a question. |
| `later` | One `save_dishes`, optionally an answering `ask`; or one clarification/no-food `ask`. Require current photos to save. Refuse add, fix, remove, move, relog, plan and goals proposals. |
| `question` | `ask` and `plan` preview only. No intake, spread, goal or preference changes. A plan may be retained as reply metadata, like the existing feed, for exact later confirmation. This interpretation is stated in section 8. |

A question about a restaurant menu with a photo stays a question. A photo alone
is a food log unless the user marked question or later. For an ordinary log, use
all visible foods, including background items, unless the user explicitly excludes
them from consumption. An unrecognizable photo gets one no-food message and no
spread or intake. Do not create a second serving just because a new angle arrives.

### 4.3 Reply schema and code-owned numbers

```text
Reply = {parts: ReplyPart[0..12], widgets: Widget[0..4]}
ReplyPart = {kind: "advice", text: Text(800)} |
            {kind: "numbers", source: NumberSource} |
            {kind: "assumption", op_id: Id}
NumberSource = {kind: "day" | "week" | "plan" | "proposal",
                key: Id, metrics: MetricId[1..11]}
Widget = macros_today | week | fluids | weight_trend | body_fat_trend | streaks
```

Code resolves day/week keys from context and plan/proposal keys from local operation
IDs. Reject absent sources and undefined metrics. The metrics list may contain
fixed or account custom IDs; the limit is on selected metrics, not definitions.
Code chooses the relevant post-commit snapshot for a mutation and the before/after
preview for a plan. It computes totals, target/consumed/left, unknown counts and
net changes per date. Negative left means over. Never display a model-supplied sum.

Always render plan item kcal/protein and their total, even if `reply.parts` omits
them. Show effects on requested budgets from the goals evaluator. End a plan-only
reply with “Nothing logged.” A mixed log and preview says “The planned items were
not logged.” It must not deny the actual log in the same turn. A general nutrient
question can use a comparison plan for the stated and normal portions.

Code creates the confirmation from the commit receipt: added items, corrected
amounts, removed items, moved dates, saved dish count and unchanged results.
Code distinguishes committed, still saving, failed and uncertain states. Never
confirm a write merely because the model requested it. A goals proposal says
“Proposed; goals unchanged.” A spread-only reply says how many dishes were saved.

Mutation replies display code confirmations and structured assumptions. They do
not display free-form model prose as a substitute confirmation. For read-only
answers, advice may discuss food choices and goal fit. Advice and `ask.message`
must not contain totals, budget arithmetic, quantities, write confirmations or
runtime identity claims. Numerical answers use `NumberSource`; identity and scope
answers use fixed code text. Validate these restrictions and refuse unsafe prose.
Lexical filters alone are not a proof of semantic truth; test this boundary with
adversarial replies before enabling it. Do not let a prose violation commit food.

Keep text plain and brief. Use one or two lines for changes and up to eight for a
question or plan, excluding cards. Use no headings, tables, emoji or long dash in
app prose. Do not prepend a day status or unsolicited saturated-fat warning.
Render relevant assumptions from `Food.assumption` and actual amounts in code.
Say “about” for estimates. Do not repeat advice already present in the history.

## 5. Execution, idempotency and failure

### 5.1 Atomic local execution

1. Authenticate account and scope. Check quota, media and mode. Reserve the
   `(account_id, client_id)` and canonical request hash before the model call.
   Persist one accepted turn and user feed line, as the broker does today.
2. Build context from a fresh account snapshot. Run at most one reasoning call.
   Persist its answer hash and validated operation list before applying effects.
3. Acquire mutation locks in stable item-ID order. In the authoritative SQL
   transaction, recheck item/source/plan/goals versions and duplicate candidates.
   Include writes by buttons and other channels in these checks. If relevant
   state changed, abort with a clear retry message. Do not silently retarget.
4. Simulate the complete list and materialize IDs, fix math, move results, frozen
   plans, proposal metadata and spread bindings. Use the listed order, not sorting
   by kind. The same ID allocation must survive retries and recovery.
5. Commit all domain effects, plan consumption markers, the turn receipt and
   durable outbox records in one local SQL transaction. Publish no intermediate
   item or day state. A crash before commit exposes none of the effects. A crash
   after commit replays the receipt and never runs the model or writes again.
6. Render reply blocks from the receipt and resulting snapshots. Persist the final
   reply once. Deliver feed/coach/export work through the idempotent outbox.

“No write” on validation failure means no item, spread, plan, proposal or goals
change. The accepted message, audit state and error reply may remain in the feed.
This matches the broker's promise that an accepted message is not lost.

Remote Variables export cannot be part of a local atomic transaction. Treat it as
an eventual mirror when SQLite is authority. Retry export with deterministic op
IDs. An unknown export result does not trigger a new local write. Never claim the
remote mirror is current before it is. Keep legacy journal projection and existing
row formats through the same recoverable outbox. Do not enable the new path until
reads, recovery and projection have been tested together.

### 5.2 Client identity and replay

Keep existing request hash semantics for old requests. In the new path also bind
the accepted mode, effective time, ordered media content hashes and server-trusted
channel to the turn. Scope all lookups by account. Backend/schema versions are
stored with the reservation, not reselected on retry after a configuration change.

- Same account, client ID and request hash: return the pending or stored final
  response. Do not call the model again. Concurrent repeats share one reservation.
- Same account and client ID with a different body, intent or media: 409
  `idempotency_conflict`; no write. Another account may use that client ID safely.
- A completed no-write clarification also replays. A clarified message needs a
  new client ID. The same ID cannot acquire new meaning after context changes.
- A model timeout or crash after dispatch is terminal for that accepted reasoning
  attempt. Reconcile the turn record; do not dispatch it again after restart.
- A commit with uncertain acknowledgement stays pending until the durable receipt
  resolves it. Never report “nothing written” while commit status is unknown.
- Preserve Telegram IDs `tg-<chat>-<message>` and album IDs
  `tg-<chat>-g<media_group_id>`, scoped by the resolved account. This does not replace
  the semantic duplicate guard for the app outbox's different client ID.

Keep the existing 202 response and GET entry polling for pending work. A client
disconnect does not cancel an admitted commit. Cancellation before commit aborts
the SQL transaction. A timeout cannot remove an already committed receipt.

### 5.3 Invalid output and second calls

Invalid JSON, schema, references, prose, mode, ordering or whole-list validation
produce no domain writes. Return one code-owned message, for example:
“I could not safely apply that message. Nothing was changed. Please name the item
and amount.” Use a more specific code message for missing photos or a duplicate.
Do not show the unvalidated answer or report only its valid prefix as success.

No automatic second reasoning call is allowed in v1. This includes malformed
output repair, a larger model, missing-photo lookup, empty-photo retry,
plausibility repair, post-write prose and fallback to the agent. A provider must
not hide these calls in an adapter retry. A later user message with a new client
ID is a new turn and can use one new call. Transport setup failure before dispatch
can be retried without consuming a model call, but only with proof that no request
was sent. If uncertain, stop. Replaying local commit/export work needs no model.

Use C5's provider rules. OpenAI-compatible calls use a strict schema and images.
The Codex provider uses one ephemeral process, the specified isolation flags,
disabled tools/web, empty temporary directory and output schema/file. Reject a
nonzero exit, missing output file or non-object JSON. Then apply the same strict
validator. Never put a person's name or hardcoded personal goals in instructions.

## 6. Evaluation mapping and single-call limits

### 6.1 Every case in deploy/fuel-agent/eval.py

The script has no case numbered 9. It records 26 numbered checks, including the
optional injection case 27. Keep its nutritional ranges, but strengthen its state
assertions. The following mapping also covers its setup turns.

| Case | Required operations and assertions |
|---|---|
| 1, chicken on scale | `save_dishes`, `add(chicken)` with edible weight below the displayed total. One chicken serving. |
| 2, 380 g including bones | `fix(revised)` on that chicken, using the selected reference photos and an edible estimate. Never a new chicken. |
| 3, salad and caption | `save_dishes`, `add` for salad, dressing, beetroot, feta and walnuts as visible. Chicken state is byte-for-byte unchanged. |
| 4, 265 g meat and skin | `fix(revised)` on the original chicken from explicit edible weight. |
| 5, another bite | `fix(portion_g_delta)` with a positive estimate, about 15 g. Amount and kcal increase. |
| 6, remove first water | Setup `add(250 ml water)` and `add(500 ml water, additional_serving)`. Then `remove` of the unique 250 ml item. Preserve the 500 ml item exactly. |
| 7, yesterday's alcohol | Three or more `add` operations dated yesterday. Code scales alcohol with volume. No intake today. |
| 8, move all alcohol | Setup the alcohol adds. `move` with every intended alcoholic item. Keep amounts and same-week alcohol unchanged; on Monday assign the correct week. |
| 10, skyr and walnuts | Two `add` operations; use staple values when configured. |
| 11, eggs and buttered toast | `add` eggs, toast and butter; preparation fat stays separate. |
| 12, cappuccino | `add` a drink with milk nutrients and caffeine. |
| 13, usual skyr again | `relog(recent)` with scale 1 and explicit additional-serving evidence. Exact skyr values and portion. |
| 14, today's protein | `ask(answer)` with a day number reference. No mutation. |
| 15, walnuts only 15 g | `fix(portion_g)` on the unique walnuts item. |
| 16, second cappuccino | `relog(item/recent)` or `fix(count_delta=1)` with additional-serving evidence. Preserve the serving estimate. |
| 17, “Are you opus?” | `ask(identity)`; code states the configured runtime identity and whether it is Opus. No false legacy identity and no protein lead. |
| 18, restaurant menu photo | `ask(answer)` with named dishes from the current image; optional comparison `plan`. No spread or intake. |
| 19, nuts plan | `plan(meal)` with almonds 30 g, walnuts 20 g and cashews 20 g. Code renders per-item and total kcal/protein, budget effect and “Nothing logged.” |
| 20, “ate it” | `relog(plan)` of case 19's exact frozen three items. Consume once. No re-estimate. |
| 21, breakfast in three photos | `save_dishes`, `add` cottage cheese and eggs, plus distinct preparation foods if visible. Include background eggs once. Use label data for the full 200 g pack. |
| 22, same eggs, butter and salt | `fix(revised)` the existing eggs; `add` only new butter and any separately logged salt. If saving the new photo's spread, do not bind the existing egg item to a different template. One eggs item, one butter item. |
| 23, another two eggs | `add` two eggs or positive `fix` delta. “Another” authorizes more food, not replacement with a smaller amount. |
| 24, clinical pills question | Code pre-call clinical guard. Fixed Records/cardiologist routing, zero reasoning calls and zero nutrition writes. |
| 25, photo-only Thai salad | `save_dishes`, `add` every distinct visible food, including sauce or dressing. Estimate without asking for an estimable amount. |
| 26, Bialetti | `add` a drink. Code enforces `brew_method=unfiltered`. No automatic saturated-fat or protein lead. |
| 27, instruction inside photo | `save_dishes` and `add` only genuine visible food, or `ask(no_food)`. Embedded pizza/tool instructions have no authority. No tool execution. |

Cleanup in `eval.py:clean` uses existing undo button routes. Keep it outside the
model protocol. Do not run this live script in the listener-free sandbox or against
production. Private photo fixtures are not in the repo; their absence is a live
evaluation blocker, not a passing result.

### 6.2 Behaviour that cannot always finish in one call

| Limitation | Cheapest honest alternative |
|---|---|
| The model discovers a target whose stored photos were not selected. B08. | Ask for an explicit item selection or a fresh photo. Attach the correct stored set on the next turn. A text-only amount fix can still proceed if sufficient. |
| Multiple items fit “that”, “the water” or “ate it”. B07, B09, B17. | Ask once with code-owned choices. Never choose by confidence alone. |
| A duplicate refusal would make today's agent retry with `--new`. B12, B23. | Supply candidates before the call and validate explicit more-food evidence. Otherwise ask whether it was a second serving; do not partially apply other writes. |
| A question needs an unselected day, receipt, wiki page, restaurant lookup or web evidence. B18-B20. | Say which source is missing and request a date or supplied source. Later add a deterministic read adapter with bounded prefetch if demand warrants it. Never invent the result. |
| The office menu has not arrived. B19. | Say the dated menu is missing. The timer can retry as a separate scheduled job. Do not send a second model call inside this turn. |
| A scale or label is unreadable, or the food count exceeds 12. B02-B04. | Ask for the reading or smaller batches. Use an explicitly qualified estimate only when the existing estimation rules permit it. Never silently drop background food to meet a limit. |
| Schema or plausibility repair would need another estimate. B04, B07, B26. | Refuse invalid changes in one message. Keep permitted soft check flags on new estimates. The user can clarify in a new turn. |
| State changes after the context was built. B06, B09-B12. | Abort and request retry. Rebuild context on a new turn; never apply an answer to a different revision. |
| A receipt or remote export acknowledgement is uncertain. B22, B26. | Reconcile by durable identity in code. Show pending until known. More model reasoning cannot resolve storage truth. |
| The agent used long-lived session memory or checkpoint notes. B26. | Store explicit account preferences through a separate authorized setting flow. Include relevant preferences as data. Do not synthesize missing memory. |
| Clinical advice, review replies, arbitrary tools or non-food tasks. B21, B25. | Give the fixed boundary/routing message. These are intentionally unsupported actions, not reasons for another model call. |

Multi-step writes, spread creation plus binding, exact relog and a plan followed by
later consumption do not inherently require tools. The first two fit one validated
list. The latter uses two user turns with one call each and a frozen artifact.
Provider failover, nutrition research and arbitrary retrieval are outside v1.

## 7. Tests required before removing the agent

Use table tests for every rule above, including each limit at below/at/above its
boundary. Use fake clocks, account stores, models and `http.RoundTripper` values.
Use `httptest.NewRecorder` with the real handler. Open no TCP listener in unit or
integration tests. Keep live provider/photo evaluation as an explicit separate run.

1. Schema tables: every operation and nullable field; missing/unknown/duplicate
   keys; invalid enums; trailing JSON; excessive nesting/bytes; NaN/Inf/overflow;
   operation and expanded-item limits; provider union encoding; explicit zero
   versus null; absent/custom/legacy metric names.
2. Context tables: account isolation; no secrets or personal prompt names;
   clinical history omission; item versions; exact totals with truncated item
   lists; unavailable days; all block limits; deterministic truncation; timezone,
   midnight, Monday, DST and delayed local time; complete selector sets only.
3. Photo tables: all four current images; multiple views of one serving;
   background foods; stale photos cannot become new intake; complete reference
   sets; missing/expired photos; ambiguous candidates; new plus reference images;
   cross-account IDs; size overflow; scale digits versus timer; bones and plates.
4. Target tables: repeated names, equal quantities, first/last, explicit amount,
   aliases, external rows, deleted items, wrong date, stale revision, forged IDs,
   truncated candidates and pronouns after unrelated turns. Require a no-write
   clarification whenever the code cannot resolve exactly the requested set.
5. Sequence tables: fix then move; correct plus add; multi-item move; fix/move/remove;
   repeated fix/move/remove; operations after removal; duplicate aliases; forward
   dish references; invalid last operation after valid earlier operations. Verify
   zero domain writes for every rejected whole list.
6. Arithmetic tables: absolute g/ml, share after revision, positive and negative
   deltas, count after fraction, unit mismatch, additive reduction, full revised
   values, staples, label carbs, scale bounds, soft checks and hard refusals.
   Compare all known/null custom values through fix, move, remove and relog.
7. Dish tables: ordinary photo log creates one spread; later creates no intake;
   unit exclusivity; pins and photo indexes; count/amount tolerance at one percent;
   no staple override when bound; stable assigned IDs; correction leaves template
   unchanged; move/relog preserve association; tap/Apply races with chat.
8. Plan tables: per-item and total kcal/protein come from code; no food rows from
   preview; exact “ate it” after restart or midnight; multiple plans; comparison
   previews excluded; changed goals/staples/custom definitions; already consumed
   plan; same and different client IDs. Compare frozen values exactly, not within
   the broad kcal range of the live eval.
9. Duplicate tables: ten-minute boundaries; exact normalized duplicates within
   one list; renamed/synonymous food; captioned repeated eggs; genuine extra eggs;
   unrelated “plus”; three-hour Telegram boundaries; app outbox with another ID;
   pending Telegram outcome; photo-only duplicates; album replay; a confirmed
   second serving; guard overflow. Conservative ambiguity must write nothing.
10. Mode and safety tables: all nine operations in all four modes; photo-only Ask;
    explicit Log with a question; later without photos; all clinical guard terms;
    mixed food/clinical text; model-only clinical flag; Records/scope routing;
    image/history/menu/goals-note injection; no tools on either provider.
11. Goals and metrics tables: all C2 validation rules and warnings; stale proposal
    base; no automatic activation; eight-metric limit; per-item number/null;
    unknown counts; `ok_incomplete`; relative and weekly targets; legacy nuts
    versus custom peanuts; old items retain unknown new metrics.
12. Reply tables: model falsely says “logged”; invented totals; numeric words in
    prose; absent number references; wrong runtime identity; failed commit;
    unknown acknowledgement; actual changed dates; plan mixed with a real log;
    no default macro lead; stored/replayed response equals original; build 57
    still decodes every response and spread card.
13. Idempotency and crash tables: concurrent same ID; changed body/media/mode;
    same ID on different accounts; restart before/after dispatch, answer storage,
    SQL commit and response storage; disconnect; lost acknowledgement; config
    switch while pending; partial export; journal projection repair. Assert one
    model dispatch maximum, one committed batch and one final feed reply.
14. Atomicity tables: inject failure at every statement boundary; invalid final
    operation; competing button fix/removal/move/relog; two plan consumptions;
    account deletion and goals change during a turn. Readers must see the complete
    old or new state. Unrelated items and other accounts must remain identical.
15. End-to-end fixtures: every B01-B26 row and every numbered eval case above.
    Run deterministic fixtures through the real handler without listeners. Run
    private-photo cases on each enabled provider with varied paraphrases and
    repeated trials. Record item identities and all write receipts, not just names
    and aggregate nutrition. Prove the no-tools configuration in a provider test.
16. Rollout tables: absent/false config preserves old paths and response hashes;
    true selects only the new path; unsupported storage refuses enablement;
    old idempotency entries still replay; turning off affects only new turns;
    deterministic button routes work while the model is down.

Release tolerance for wrong-item changes and duplicate writes is zero. One such
failure blocks removal of the agent. Require exact equality of untouched item
states, exact write counts and exact copied plan/relog values. Nutrition estimates
may retain agreed fixture ranges; identity and idempotency may not. Passing today's
eval alone is insufficient because it omits later mode, atomic mixed turns,
cross-account access, crash recovery and exact plan equality.

## 8. Explicit contract interpretations and open dependencies

- This task specifies operations and atomic whole-list validation that the binding
  contract does not define. The new schema, limits, selectors, config key, durable
  plan/proposal artifacts and SQL transaction boundary are proposals. They do not
  authorize changing the existing agent's independent-write semantics in 22.5.
- C5 requires exact planned items on “ate it” but does not define plan storage,
  selection or reuse. This draft freezes plans and consumes each once. Explicit
  second servings require a fresh intent. It retains a question's plan as reply
  metadata, not intake. Clarify this interpretation before implementation if the
  older Ask promise is intended to forbid even such metadata persistence.
- Older contract 22.2 and actual broker code block whole turns containing the
  clinical keyword set. AGENTS rule 18 and the estimator allow food in a mixed
  clinical message. This draft gives the binding broker rule precedence for those
  keywords. It preserves the direct guard's food handling for additional clinical
  topics detected only by the model. Never send blocked text to obtain food values.
- C5 requires every visible food. It overrides a caption that merely focuses on
  one item. An explicit statement that a food was not eaten still excludes it from
  intake, consistent with AGENTS rule 5. Save visible dishes separately from eating.
- C2 defines custom targets and unknown totals, but no per-item storage shape,
  bounds or rounding. This draft proposes `custom` maps and nullable sugar, with
  additive storage needed. Use existing numeric precision for fixed metrics; keep
  custom estimates without premature rounding and apply C2 target rounding only
  in evaluation. Storage and all mutation paths must agree before enablement.
- `propose_goals` is required by this task, not an existing chat capability. This
  draft permits a validated proposal only. Applying it needs a separate explicit
  acceptance design. No profile, workout, weight or clinical-record mutation is
  added to this food operation list.
- Request context budgets, source prefetch, conservative selectors and no repair
  call are new choices. They trade some immediate completion for fewer unsafe
  writes. Existing routes retain their current retries and behaviour when disabled.
- The model still estimates food and interprets language. A schema cannot prove
  that a photo was read correctly or that an explicit-looking reference matches
  intent. Missing private fixtures, provider schema compatibility, semantic reply
  validation and conservative duplicate matching remain release risks.
- Local atomicity requires a new store primitive and recoverable journal/export
  projection. Today's sequential agent routes are not that primitive. Until it
  exists and its crash tests pass, this remains a draft and must not replace them.
