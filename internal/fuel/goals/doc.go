// Package goals validates and evaluates fuel.goals/1 documents without I/O.
// Call Validate before Evaluate. Validate uses the current UTC year for age.
// Warnings inspect every target using baseline energy and the document's mass.
// Weekly warning thresholds use the daily equivalent. Conditional targets are
// inspected even when no workout is supplied.
//
// The contract leaves custom maxima unspecified. Custom g, mg and ml metrics use
// daily maxima of 1000, 1500 and 10000. Count and servings use 1000.
// Count and servings retain their precision. Range limits round independently
// from the unrounded centre. Status compares the displayed, rounded limits.
// Unknown counts describe today's missing items, including in weekly states.
// Weekly relative targets use this date's unrounded daily value times seven.
// Weekly status compares week intake with the full target without prorating.
// Updated and basis are opaque text. Character limits count Unicode code points.
// JSON fields use exact names and cannot be null or repeated. Optional fields
// may be omitted. Profile fields are optional; an energy block needs a mode.
// Workout thresholds use whole minutes. Local is not an account time zone.
package goals
