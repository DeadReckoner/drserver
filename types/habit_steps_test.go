package types

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestValidateHabitStepInputs(t *testing.T) {
	id := "6F9619FF-8B86-D011-B42D-00C04FC964FF"
	steps, err := ValidateHabitStepInputs([]HabitStepInput{
		{Title: "  Hydrate "},
		{StepID: &id, Title: "Journal"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if steps[0].Title != "Hydrate" || steps[0].Position != 0 || steps[0].StepID != "" {
		t.Errorf("step 0 = %+v", steps[0])
	}
	if steps[1].StepID != strings.ToLower(id) || steps[1].Position != 1 {
		t.Errorf("step 1 = %+v (ids are normalized to lowercase)", steps[1])
	}

	if steps, err := ValidateHabitStepInputs(nil); err != nil || len(steps) != 0 {
		t.Errorf("nil input: steps=%v err=%v", steps, err)
	}

	// 200 multi-byte characters is within the limit: it counts characters,
	// like char_length in Postgres, not bytes.
	if _, err := ValidateHabitStepInputs([]HabitStepInput{{Title: strings.Repeat("é", 200)}}); err != nil {
		t.Errorf("200 characters rejected: %v", err)
	}

	tooMany := make([]HabitStepInput, MaxHabitSteps+1)
	for i := range tooMany {
		tooMany[i] = HabitStepInput{Title: "s"}
	}
	bad := "not-a-uuid"
	cases := []struct {
		name string
		in   []HabitStepInput
		want error
	}{
		{"too many", tooMany, ErrTooManyHabitSteps},
		{"blank", []HabitStepInput{{Title: " \t "}}, ErrInvalidHabitStepTitle},
		{"too long", []HabitStepInput{{Title: strings.Repeat("a", 201)}}, ErrInvalidHabitStepTitle},
		{"bad id", []HabitStepInput{{StepID: &bad, Title: "x"}}, ErrInvalidHabitStep},
		{"duplicate id", []HabitStepInput{{StepID: &id, Title: "x"}, {StepID: &id, Title: "y"}}, ErrDuplicateHabitStep},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateHabitStepInputs(tc.in); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}

	if _, err := ValidateHabitStepInputs(tooMany[:MaxHabitSteps]); err != nil {
		t.Errorf("exactly %d steps rejected: %v", MaxHabitSteps, err)
	}
}

func TestHabitSteps_MarshalNeverNull(t *testing.T) {
	b, err := json.Marshal(Habit{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"steps":[]`) {
		t.Errorf("zero Habit marshals steps as %s", b)
	}
	b, _ = json.Marshal(HabitStepCheckResponse{})
	if !strings.Contains(string(b), `"checked_step_ids":[]`) {
		t.Errorf("zero response marshals as %s", b)
	}
	b, _ = json.Marshal(HabitSteps{{StepID: "a", HabitID: "h", Title: "t", Position: 2}})
	if string(b) != `[{"step_id":"a","title":"t","position":2}]` {
		t.Errorf("step JSON = %s", b)
	}
}
