package goals

import (
	"fmt"
	"testing"
)

func TestIntegralJSON(t *testing.T) {
	for _, tc := range []struct {
		raw            string
		min, max, want int
		ok             bool
	}{
		{"16", 0, 100, 16, true}, {"16.0", 0, 100, 16, true}, {"16e0", 0, 100, 16, true}, {"1.6e1", 0, 100, 16, true}, {"1600e-2", 0, 100, 16, true},
		{"2010.0", 1900, 2026, 2010, true}, {"2010e0", 1900, 2026, 2010, true}, {"2.010e3", 1900, 2026, 2010, true},
		{"0e999999999999999999999", 0, 100, 0, true}, {"-0.0", 0, 100, 0, true}, {" 16.00 ", 0, 100, 16, true},
		{"100", 0, 100, 100, true}, {"101", 0, 100, 0, false}, {"-1", 0, 100, 0, false}, {"1899.0", 1900, 2026, 0, false}, {"2027e0", 1900, 2026, 0, false},
		{"16.5", 0, 100, 0, false}, {"16.00000000000000001", 0, 100, 0, false}, {"2010.00000000000000001", 1900, 2026, 0, false},
		{`"16"`, 0, 100, 0, false}, {"null", 0, 100, 0, false}, {"[]", 0, 100, 0, false}, {"{}", 0, 100, 0, false}, {"true", 0, 100, 0, false},
		{"1e1000000000", 0, 100, 0, false}, {"1e-1000000000", 0, 100, 0, false}, {"1e999999999999999999999", 0, 100, 0, false}, {"16 17", 0, 100, 0, false},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			n, ok := IntegralJSON([]byte(tc.raw), tc.min, tc.max)
			if ok != tc.ok || ok && n != tc.want {
				t.Fatalf("got %d,%t", n, ok)
			}
		})
	}
}

func TestGoalsIntegralDecoding(t *testing.T) {
	for _, value := range []string{"2010", "2010.0", "2010e0", "2.010e3", "201000e-2"} {
		t.Run(value, func(t *testing.T) {
			d, err := Decode([]byte(fmt.Sprintf(`{"schema":"fuel.goals/1","profile":{"birth_year":%s},"targets":[{"metric":"protein_g","kind":"floor","value":{"abs":30},"when":{"workout_minutes_min":4.5e1}}]}`, value)))
			if err != nil || d.Profile == nil || *d.Profile.BirthYear != 2010 || d.Targets[0].When.WorkoutMinutesMin != 45 {
				t.Fatalf("%+v %v", d, err)
			}
		})
	}
	for _, raw := range []string{
		`{"schema":"fuel.goals/1","profile":{"birth_year":2010.00000000000000001}}`,
		`{"schema":"fuel.goals/1","profile":{"birth_year":2010.0,"birth_year":2000}}`,
		`{"schema":"fuel.goals/1","unknown":16.0}`,
	} {
		t.Run(raw, func(t *testing.T) {
			if _, err := Decode([]byte(raw)); err == nil {
				t.Fatal("accepted invalid document")
			}
		})
	}
}

func TestNormalizeIntegralNumbers(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`{"text":"16.0 and \"2010e0\"","n":1.6e1,"fraction":16.5}`, `{"text":"16.0 and \"2010e0\"","n":16,"fraction":16.5}`},
		{`[0.0,-16.0,2010e0,null,"16.0"]`, `[0,-16,2010,null,"16.0"]`},
		{`{"x":16.0,"x":17e0}`, `{"x":16,"x":17}`},
		{`invalid 16.0`, `invalid 16.0`},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			if got := string(NormalizeIntegralNumbers([]byte(tc.raw))); got != tc.want {
				t.Fatalf("%s", got)
			}
		})
	}
}
