package goals

import "math"

// RangeTolerance returns the explicit tolerance or the schema default.
func RangeTolerance(t Target) float64 {
	if t.Tolerance != nil {
		return *t.Tolerance
	}
	return .1
}

// ClampEnergyRange moves the centre first, then narrows the range to fit.
// Round tolerance down to three decimals so storage cannot widen the range.
func ClampEnergyRange(centre, tolerance, low, high float64) (float64, float64) {
	centre = math.Max(low, math.Min(high, centre))
	tolerance = math.Max(0, math.Min(tolerance, math.Min((centre-low)/centre, (high-centre)/centre)))
	tolerance = math.Floor(tolerance*1000) / 1000
	for tolerance > 0 && (centre*(1-tolerance) < low || centre*(1+tolerance) > high) {
		tolerance = math.Max(0, math.Round(tolerance*1000-1)/1000)
	}
	return centre, tolerance
}
