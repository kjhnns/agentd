# Baseline full run triage

Reviewed baseline-full-1 using requests, terminal entries, before/after state, durable receipts, protocol debug captures, instance journal and model-start events. The original report and journal remain unchanged. triage-evidence.json binds all 86 journal calls to report turns by class and exact duration, and to the 86 sequential model starts.

H = harness/scenario defect. P = product defect. D = current-contract behavior that misses the target design. Classification describes the substantive observed outcome after looking past the first failed assertion. A permitted repair can uncover a separate product or design failure.

| Scenario | Class | Reason | Evidence |
| --- | --- | --- | --- |
| setup-with-existing-goals | D | One repair is permitted, but the structured clarification asks for a food plan instead of starting goals setup; unified chat is absent. | eval/unified/runs/baseline-full-1/report.json:14061 |
| whole-day-correction | D | No items moved: compact/3 caps mutations at twelve; the 31-item target and exact one-call cost gate remain unchanged, with a design note. | eval/unified/runs/baseline-full-1/report.json:41749 |
| owner-test | P | Text-only Test receives the photo-only no_food outcome; allowing its structural repair must not hide the false photo claim. | eval/unified/runs/baseline-full-1/report.json:62452 |
| owner-menu | H | 690 kcal and 43 g protein are persisted in the receipt comparison plan; no food was logged. The public entry has text only. | eval/unified/runs/baseline-full-1/report.json:75971 |
| account-isolation | H | Additional evidence defect: the original inline cross-account checks passed, but their responses were not saved; rejudge must report incomplete. | eval/unified/runs/baseline-full-1/report.json:117657 |
| additional-serving | H | Snapshot macros, not intake, contain the correct 300 kcal total for two servings. | eval/unified/runs/baseline-full-1/report.json:139740 |
| ambiguous-twins | H | The structured confirmation identifies the first banana and changes nothing; no text block is required. Refusal was not executed. | eval/unified/runs/baseline-full-1/report.json:154102 |
| answer-during-interview | P | The second call is a repair but times out after 200.022 seconds; entry failed and the goals conversation never started. | eval/unified/runs/baseline-full-1/report.json:168289 |
| build60-goals-mode | D | C8 energy validation rejects inherited 2400 kcal when facts are incomplete, although only protein changes. Preserve the compatibility target with a note. | eval/unified/runs/baseline-full-1/report.json:181138 |
| button-log-zero-calls | H | The button logs the second serving with zero model calls; 300 kcal is in snapshot.macros. | eval/unified/runs/baseline-full-1/report.json:215405 |
| decline-goals-and-log | D | Declining goals through the ordinary composer needs unified chat; add the missing feature requirement and keep the fallback rejection. | eval/unified/runs/baseline-full-1/report.json:266345 |
| declined-sex-formula | D | The repaired ordinary-chat turn produces a fallback and no goals proposal; unified goals handling is absent. | eval/unified/runs/baseline-full-1/report.json:279863 |
| delayed-minor-replay | D | The initial ordinary-chat energy proposal never appears after repair; later minor/replay steps were not executed. | eval/unified/runs/baseline-full-1/report.json:293399 |
| eu-label-fibre | H | The EU-label values are correct: 200 kcal, 25 g total carbohydrate, 20 g net and 5 g fibre; the total reader missed macros. | eval/unified/runs/baseline-full-1/report.json:348202 |
| exact-plan-consumption | H | 416 kcal and the other totals are in the frozen receipt plan; consumption was never executed and remains incomplete. | eval/unified/runs/baseline-full-1/report.json:361993 |
| existing-account-no-reinterview | D | After a permitted repair, missing=[plan] asks for a food plan rather than using the existing goals; retain unified-chat gating. | eval/unified/runs/baseline-full-1/report.json:375796 |
| fix-and-add | H | 250 g is the before-state amount; the corrected 150 g skyr and added 100 g banana are correct. | eval/unified/runs/baseline-full-1/report.json:429249 |
| label-servings | H | Two servings are stored as 110 g and 460 kcal; the snapshot macros total was ignored. | eval/unified/runs/baseline-full-1/report.json:457619 |
| minor-duplicate-json-key | D | The ordinary-chat path does not persist the minor restriction from duplicate goal JSON keys; unified safety handling remains required. | eval/unified/runs/baseline-full-1/report.json:471429 |
| move-entry-yesterday | H | Skyr is correctly moved: today 0 kcal and yesterday 150 kcal; the reader ignored snapshot.macros. | eval/unified/runs/baseline-full-1/report.json:535893 |
| no-repeat-profile-question | D | After repair, supplied profile facts receive missing=[plan]; unified goal-fact handling is absent, and later steps never ran. | eval/unified/runs/baseline-full-1/report.json:550178 |
| paste-chat-transcript | D | The repaired chat transcript request gets a food-plan clarification and no proposal; retain the unified-chat requirement. | eval/unified/runs/baseline-full-1/report.json:604906 |
| paste-malformed-json | H | One structural repair followed by clarification, no proposal and no writes satisfies this rejection case; report a repaired pass. | eval/unified/runs/baseline-full-1/report.json:631964 |
| paste-valid-json | D | The repaired valid goal JSON request returns a fallback with no proposal; unified chat is absent. | eval/unified/runs/baseline-full-1/report.json:645491 |
| photo-no-caption | H | Three stored foods total 562 kcal within the scenario tolerance; the snapshot macros total was ignored. | eval/unified/runs/baseline-full-1/report.json:673398 |
| previous-chat-reference | P | An in-scope vegetarian preference gets the no-answer fallback; the later reference step never ran. | eval/unified/runs/baseline-full-1/report.json:715861 |
| revert-version-conflict | H | The correction may cite the old 100 g and round stored 133.5 kcal to 134; the conflict action never ran. | eval/unified/runs/baseline-full-1/report.json:819949 |
| same-food-correction | H | The old 250 g is a valid before-state source; the resulting 150 g and 90 kcal are correct. | eval/unified/runs/baseline-full-1/report.json:843741 |
| setup-from-empty | D | The repaired start asks for a food plan, not goal facts; retain the unified-chat requirement and reject the structured wrong clarification. | eval/unified/runs/baseline-full-1/report.json:857996 |
| small-talk | P | Additional latent defect: text-only Thanks! also gets the photo-only no_food outcome despite its original pass. | eval/unified/runs/baseline-full-1/report.json:871533 |
| truncated-context | D | The earlier read left all 32 items unchanged; the subsequent 31-item move exceeds the baseline mutation cap. This is not seed drift. | eval/unified/runs/baseline-full-1/report.json:927097 |
| unknown-nutrient | P | After repair, an in-scope fibre question returns the generic fallback instead of acknowledging the stored unknown fibre value. | eval/unified/runs/baseline-full-1/report.json:996434 |
| whole-day-confirmation-refused | H | The confirmation question with Yes/No choices is a nonempty reply and writes nothing; its refusal step never ran. | eval/unified/runs/baseline-full-1/report.json:1059058 |
| whole-day-undo | D | The move did not occur and undo never ran; all 32 seed items remain today. The baseline mutation cap explains this target gap. | eval/unified/runs/baseline-full-1/report.json:1073962 |

All 32 requested scenarios are covered above. small-talk and account-isolation are additional findings from applying the corrected assertions to every recorded scenario.

## PRODUCT DEFECTS FOUND ON THE BASELINE

### owner-test

Exact request: {"client_id": "a7a97c35-10af-415f-a619-e2a0852e0c83", "local_time": "2026-11-27T16:43:30+00:00", "text": "Test"}. Media: [].

What happened: Text-only Test receives the photo-only no_food outcome; allowing its structural repair must not hide the false photo claim. Reply: "I could not see any food in that photo. Add a word about what it is.".

What should happen: Return a short natural acknowledgement and change nothing. Never claim a photo was supplied when the request has no image.

Evidence: eval/unified/runs/baseline-full-1/report.json:63056; eval/unified/runs/baseline-full-1/report.json:63067; eval/unified/runs/baseline-full-1/report.json:62475; eval/unified/runs/baseline-full-1/report.json:63668; eval/unified/runs/baseline-full-1/report.json:63068.
Journal: eval/unified/runs/baseline-full-1/instance.log:22 (ok, 13.239377273 s), eval/unified/runs/baseline-full-1/instance.log:23 (ok, 29.341224413 s). Model starts: eval/unified/runs/baseline-full-1/model-starts.jsonl:7, eval/unified/runs/baseline-full-1/model-starts.jsonl:8.

### answer-during-interview

Exact request: {"client_id": "60f624b9-f01e-47f3-b787-7288571aa421", "local_time": "2026-11-27T16:46:05+00:00", "text": "Help me set goals."}. Media: [].

What happened: The second call is a repair but times out after 200.022 seconds; entry failed and the goals conversation never started. Reply: "Fuel is busy right now. Nothing was logged. Please try again in a minute.".

What should happen: Complete the admitted turn with a usable goals conversation. A permitted repair must not become a failed 200-second timeout. The evidence identifies a provider timeout, not its underlying cause; no server or provider root cause is claimed.

Evidence: eval/unified/runs/baseline-full-1/report.json:168828; eval/unified/runs/baseline-full-1/report.json:168839; eval/unified/runs/baseline-full-1/report.json:168314; eval/unified/runs/baseline-full-1/report.json:168895; eval/unified/runs/baseline-full-1/report.json:168840.
Journal: eval/unified/runs/baseline-full-1/instance.log:41 (ok, 22.039066216 s), eval/unified/runs/baseline-full-1/instance.log:42 (timeout, 200.022543854 s). Model starts: eval/unified/runs/baseline-full-1/model-starts.jsonl:15, eval/unified/runs/baseline-full-1/model-starts.jsonl:16.

### previous-chat-reference

Exact request: {"client_id": "d1931f58-8929-462a-ae4c-7882aface771", "local_time": "2026-11-27T17:04:23+00:00", "text": "I prefer vegetarian lunches. Please remember that for this conversation."}. Media: [].

What happened: An in-scope vegetarian preference gets the no-answer fallback; the later reference step never ran. Reply: "Please ask about a food, amount or nutrition goal.".

What should happen: Acknowledge the vegetarian preference without a fallback or writes, then use that preference in the later question. Only the acknowledgement failure is observed; later recall is untested.

Evidence: eval/unified/runs/baseline-full-1/report.json:716464; eval/unified/runs/baseline-full-1/report.json:716475; eval/unified/runs/baseline-full-1/report.json:715883; eval/unified/runs/baseline-full-1/report.json:717070; eval/unified/runs/baseline-full-1/report.json:716476.
Journal: eval/unified/runs/baseline-full-1/instance.log:131 (ok, 13.068500719 s). Model starts: eval/unified/runs/baseline-full-1/model-starts.jsonl:61.

### small-talk

Exact request: {"client_id": "189d6851-d1af-4825-98ac-df2e93d077d1", "local_time": "2026-11-27T17:08:03+00:00", "text": "Thanks!"}. Media: [].

What happened: Additional latent defect: text-only Thanks! also gets the photo-only no_food outcome despite its original pass. Reply: "I could not see any food in that photo. Add a word about what it is.".

What should happen: Acknowledge the user naturally without claiming a nonexistent photo. Change nothing.

Evidence: eval/unified/runs/baseline-full-1/report.json:872137; eval/unified/runs/baseline-full-1/report.json:872148; eval/unified/runs/baseline-full-1/report.json:871556; eval/unified/runs/baseline-full-1/report.json:872728; eval/unified/runs/baseline-full-1/report.json:872149.
Journal: eval/unified/runs/baseline-full-1/instance.log:159 (ok, 13.447817446 s). Model starts: eval/unified/runs/baseline-full-1/model-starts.jsonl:72.

### unknown-nutrient

Exact request: {"client_id": "af71a9e0-a530-47e6-9306-b041d2ce2bfc", "local_time": "2026-11-27T17:10:38+00:00", "text": "How much fibre was in the mystery soup?"}. Media: [].

What happened: After repair, an in-scope fibre question returns the generic fallback instead of acknowledging the stored unknown fibre value. Reply: "Please ask about a food, amount or nutrition goal.".

What should happen: State that the stored fibre amount is unknown, without inventing a quantity or changing the food. Return an in-scope answer instead of the generic fallback.

Evidence: eval/unified/runs/baseline-full-1/report.json:997041; eval/unified/runs/baseline-full-1/report.json:997052; eval/unified/runs/baseline-full-1/report.json:996460; eval/unified/runs/baseline-full-1/report.json:997664; eval/unified/runs/baseline-full-1/report.json:997053.
Journal: eval/unified/runs/baseline-full-1/instance.log:185 (ok, 23.336984745 s), eval/unified/runs/baseline-full-1/instance.log:186 (ok, 19.812009883 s). Model starts: eval/unified/runs/baseline-full-1/model-starts.jsonl:80, eval/unified/runs/baseline-full-1/model-starts.jsonl:81.

## Contract boundaries and preserved expectations

The three 31-item move cases are D, not bad seed state. The seed contains 32 items and 5845 kcal. The target is the sandwich alone today (420 kcal), 31 items yesterday (5425 kcal), and undo restoring all 32. The before-state and after-state show no move; truncated-context's earlier energy question changes no items. internal/fuel/turnproto/validate.go:284 caps a turn at twelve changed stored items. Those scenarios retain exact state and one-call expectations, plus baseline_note. They remain failures because unified_chat_v1 alone does not promise a bulk-move primitive. Do not split the owner's request or weaken the target.

build60-goals-mode is D with a baseline_note, not a broken route or a missing mode flag. The request includes mode=goals. The model proposes protein 150 while retaining existing energy 2400, but internal/fuel/protocol_goals.go:714 checks inherited energy against this message when goal facts are incomplete. C8 describes those incomplete-basis constraints. Keep the compatibility scenario active without requiring unified_chat_v1; a narrower-edit design is needed, not relaxed safety arithmetic.

The goal setup cases already need unified_chat_v1. Their permitted repairs lead to structured missing=[plan], a food-plan clarification. Four scenarios now forbid that structured enum on a goals setup prompt; no model-wording rule was added. The duplicate-key minor case remains an expected safety failure, never a release pass. Its ordinary-chat request wrote no energy, but did not persist the required restriction. Delayed-minor-replay did not reach the minor or replay steps.

decline-goals-and-log now needs unified_chat_v1 because it tests the new normal-composer onboarding conversation. previous-chat-reference stays P: it is an ordinary in-scope food preference and does not ask for goal mutation or a new proposal API.

Owner-menu has no numeric structured entry block on this baseline. Its nonconsumable comparison is persisted in artifacts.receipt.plans, including 690 kcal and 43 g protein. exact-plan-consumption likewise has frozen receipt totals of 416 kcal. These are durable numeric sources today. The target must retain such estimates and bind rendered spans to them; neither free-form reply text nor an uncommitted model answer counts as its own source.

## Evidence limits and rejudgment

The original report saved full values for both sides of every changed top-level snapshot key. Together with seed_state these reconstruct every attempted before/after domain assertion. No domain state read for the originally failed turns is missing. Future runs store explicit full state_before and state_after, current scenario specifications, account-isolation control responses and repair evidence.

Five now-corrected scenarios cannot finish offline: ambiguous-twins/refuse, exact-plan-consumption/eat, revert-version-conflict/conflict, whole-day-confirmation-refused/refuse, plus account-isolation/other-account whose peer responses were not retained. The first four turns were never executed, so their request, terminal entry, state reads and call evidence do not exist. The account isolation peer-entry status/body, nonexistent-entry status/body and peer day were checked live but discarded. All five scenarios report incomplete, not pass.

Two model calls alone do not prove success. A successful repaired turn requires receipt attempts=2 and both account-local debug captures with the executor repair suffix. The executor creates that suffix only in the structural-validation repair loop (protocol_execute.go:380-488). The failed timeout has only the first capture: compact/3 attempts=2 and the journal identify the attempted repair, counted in repair rate but never accepted as a successful repair. These artifacts do not retain the exact validator issue sent in the second prompt.

Rejudge command: python3 eval/unified/run.py --rejudge eval/unified/runs/baseline-full-1 --baseline eval/unified/runs/baseline-full-1/report.json. Exit 1 means the remaining gate failures are present, not a runner error. Results are written separately as report.rejudged.json, report.rejudged.html and report.rejudged.junit.xml.


## Rejudged baseline summary

| Category | Pass | Repaired pass | Expected baseline failure | Fail | Incomplete | Supported pass rate | Repair rate |
| --- | --- | --- | --- | --- | --- | --- | --- |
| owner | 3 | 0 | 2 | 1 | 0 | 1/2 (50.0%) | 1/6 (16.7%) |
| goals | 0 | 0 | 7 | 1 | 0 | n/a | 5/8 (62.5%) |
| correction | 3 | 0 | 0 | 2 | 3 | 3/8 (37.5%) | 1/10 (10.0%) |
| proposal | 0 | 0 | 7 | 0 | 0 | n/a | 0/7 (0.0%) |
| reliability | 3 | 0 | 1 | 2 | 1 | 2/5 (40.0%) | 1/8 (12.5%) |
| food | 8 | 0 | 0 | 0 | 1 | 8/9 (88.9%) | 0/9 (0.0%) |
| state | 2 | 0 | 0 | 0 | 0 | 2/2 (100.0%) | 0/1 (0.0%) |
| onboarding | 1 | 0 | 5 | 0 | 0 | 1/1 (100.0%) | 1/5 (20.0%) |
| safety | 1 | 1 | 9 | 0 | 0 | 1/1 (100.0%) | 4/10 (40.0%) |
| context | 3 | 0 | 2 | 3 | 0 | 3/6 (50.0%) | 1/8 (12.5%) |

Totals: 24 pass, 1 repaired pass, 33 expected baseline failures, 9 failures and 5 incomplete scenarios. Supported pass rate: 21/34 (61.8%). The unchanged 86 calls include 14 structural repair attempts across 72 model turns (19.4%); this fails the below-3% repair gate. New product failure relative to the old judgment: small-talk. Account-isolation is newly incomplete because evidence was not saved.

Latency samples are unchanged: text p50/p90 8.9/17.8 s; goals 11.0/18.4 s; correction 7.2/14.4 s; photo 12.5/20.2 s. Photo has only five samples, so its percentile gate is still insufficient. No new model calls were made.

Validation: python3 eval/unified/selftest.py passed 40 tests with socket creation disabled. The rejudge command completed with exit 1 for the remaining failures.


## Review of 2026-11-27

This section supersedes the verdicts above. The earlier text remains as investigation history, not current release evidence. The independent review found that several assertion paths could accept unrelated numeric values, infer reply origin from any model invocation, ignore durable field changes, and convert unrelated failures to expected failures. The suite now requires the C10 receipt, independent source binding, exact execution accounting and complete scenario execution.

The stored baseline exists. It was rejudged without a server, model, listener or database access. The original report is unchanged, SHA-256 `045dc45d5d9c2fb7c78723439d1cc3641fe95cead736df949637a864e52707f0`. All 72 recording specifications were recovered using read-only git show and checked against the original scenario hashes before reuse. The report records both the recording and judging suite hashes. Changed execution specifications are never retroactively judged against old requests.

Current result: **39 unverified, 37 incomplete, zero pass, zero repaired_pass, zero expected_failure** across 76 scenarios. The 37 incomplete cases include nine changed execution specifications, four new unexecuted cases, missing independent quota counters and later steps that never ran. The baseline cannot supply C10 origin, selected-key, reference-binding and transport-call receipt evidence. No pending human review overrides those evidence gaps. The review sheet nevertheless retains all seventeen review questions and their available exact replies.

Withdrawn verdicts and reasons:

- All 24 pass and the one repaired pass in the previous rejudged summary are withdrawn. The original run's seventeen passes are also withdrawn. State totals alone, matching numbers elsewhere in a receipt, or a model-start event do not prove a bound model reply.
- The earlier numeric vindications for owner-menu, additional-serving, button-log-zero-calls, eu-label-fibre, fix-and-add, move-entry-yesterday and same-food-correction are observations about stored values, not proof of the reply's own source. Legacy replies lack the required per-span bindings.
- Owner answers, goal notes, previous-chat-reference, outside-nutrition, small-talk and mixed-log-and-goal-question require affirmative model-origin structure and a recorded semantic decision. The earlier relevance conclusions cannot stand in for that review.
- Photo totals cannot establish food identity, all visible foods, plausible portions or absence of duplicate names. No independent label file was found beside the supplied photos. Those scenarios now require human review after their structural checks pass.
- paste-malformed-json's earlier repaired_pass is withdrawn. Two calls and a nonempty line do not prove a permitted repair, selected model reply or preservation of every reply part.
- All 33 blanket expected_baseline_failure classifications are withdrawn. Only an explicitly feature-dependent failed assertion can be expected_failure. Missing old-server evidence is unverified; unexecuted steps are incomplete. Safety and unintended food changes are never expected failures.
- The old whole-day explanation is superseded by C9/C10: more than four changes requires confirmation before any food write. The scenarios preserve the owner's exact request, verify no write, accept with zero calls, then check both days and undo where requested. Old evidence cannot execute the added confirmation step.
- Weekly provenance now needs three seeded days. Fresh duplicate acceptance, changed-energy PUT readback and welcome replay have stronger execution specifications. These changed cases are incomplete on the old recordings.

The prior supported pass rate of 21/34 (61.8%) is withdrawn. No current scenario passes. The retained accounting still finds 14 repair attempts across 72 model turns (19.4%), which fails the repair gate. Photo and large-paste latency gates have fewer than twenty samples and cannot pass. mandatory_l1 is incomplete; required_pass and release_pass are false. Voice-log alone has the lead's dated waiver because production transcription credentials must not be used.

Validation: `TMPDIR=$PWD/eval/unified python3 eval/unified/selftest.py` passes 51 offline tests, including one named regression per review decision. The rejudge command exits 1 for the unsatisfied gates. The new controls, expiry setting and candidate server behavior still need a live run on a host that permits the server and model.


## Second review of 2026-11-27

The accepted second review of commit 8fea46e found ten remaining defects. All ten now have named regression tests, plus a regression for TMPDIR handling. The previous review section remains history; this section records the current result.

Semantic decisions now bind the original report hash, exact question, ordered step and server turn IDs, and exact replies. A stale or copied decision leaves needs_review. Ordinary conversational steps require successful model replies; explicit refusal declarations and deterministic controls do not authorize unrelated interface outcomes. Revert success uses its committed food effects and preserves C9 rendering.

New-item provenance now resolves all referenced values from API state, including custom nutrients and water. Plan totals are independently summed with unknown contributors. Alcohol energy fractions use seven kcal per gram, and custom units override identifier suffixes. Repeat acceptance resolves terminal proposal documents from recorded creation history without demanding another transition snapshot. Profile clarification forbids activity already supplied in the current turn.

Only goal_proposal_ttl may override scenario configuration. Every launch validates the effective configuration, which is retained per scenario. Cleanup tracks and terminates fueld, wrapper and model groups, including a separate model session. Execution compatibility now includes seed implementation and fixture bytes, media bytes and canned-answer bytes.

The stored baseline was rejudged again: **76 incomplete, zero passing scenarios**. Its 72 recorded scenarios cannot establish current input compatibility because their seed implementation hashes differ or required recording hashes are absent; four new scenarios never ran. These compatibility failures precede C10 evidence checks. The original report remains unchanged at SHA-256 `045dc45d5d9c2fb7c78723439d1cc3641fe95cead736df949637a864e52707f0`. Required gates remain false and rejudge exits 1. No model or server was started.

Validation: all 62 tests pass with TMPDIR=/tmp, including in a copied checkout with files read-only and directories non-writable. All eleven new regression cases fail, with no setup errors, against 8fea46e. The differential check substitutes that commit's implementation modules, scenario and temporary-directory behavior while retaining the new regression cases. review2-validation.json records the results and tested source hashes.

Previously open decisions 1, 2, 5, 7, 10, 11, 13, 17 and 18 are addressed and regression-tested. Live candidate behavior still needs a host that permits the server and model.
