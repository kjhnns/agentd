package turnproto

// Integration contract:
//
// Decode bounds the original provider bytes before inspecting the envelope.
// Validate checks the complete list and seals a copied pre-call context.
// Simulate returns detached receipts, previews and touched-day contributions.
// WriteIntents returns an ordered snapshot of the simulated writes.
// DecodeReply checks optional wording without changing those operations.
// Commit authorization, version rechecks and durable plan consumption stay outside
// this package. The caller must perform them atomically under its lifecycle gate.
//
// Context supplies code-resolved selectors and food-specific serving evidence.
// DuplicateSets must include local and Telegram candidates, including overflow.
// An empty DuplicateSets means the caller found no candidates.
// An incomplete or unresolved matching set refuses the entire addition.
// NewMeasurements authorizes replacement of a previous scale reading.
// PhotoLog and RequiredDishNames carry the caller's photo coverage facts.
// The validator cannot infer food identity or natural-language intent.
//
// Dates is an allowlist for writes and evaluated previews.
// Future plans require explicit projected targets.
// A move with null time preserves the stored clock.
// Other null times remain unresolved for the caller's admitted-turn defaults.
// Imported mutations require explicit supported forms and capabilities.
// Snapshot aliases must describe exactly the same canonical item.
//
// Fixed estimates and scaled fixed metrics round to tenths, half away from zero.
// Custom values never round during normalization, scaling or summation.
// Exact scale-one relogs preserve the source's numeric precision and nulls.
// A deterministic fix must leave a base share in (0, 4], including delta forms.
// New estimates retain soft plausibility check flags.
// Impossible mass or energy density fails, and every implausible revision fails.
// Per-item custom limits follow units; goals limits use C2's separate unit table.
// Retained metadata must include the description before an exact relog.
//
// Goals proposals use required nullable fields for optional C2 fields on the wire.
// Result.Proposals omits those nulls to produce ordinary C2 documents.
// TimeZones must contain names already checked by the caller with time.LoadLocation.
// This keeps timezone database reads outside the pure package.
// UTC needs no lookup; Local is never accepted.
// Goal warnings and resolved budgets belong to the existing goals evaluator.
// ReplyContext carries the availability of those evaluated facts.
// The renderer must resolve references again against the committed snapshot.
// Clinical detection and code-owned ask purposes suppress optional reply parts.
// The provider schema needs provider compatibility testing before enablement.
