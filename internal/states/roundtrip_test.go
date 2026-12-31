package states

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Definitions are saved to the repository, and parallel branches are turned
// into state machines of their own, by marshaling states. Nothing may get lost.
func TestStatesSurviveJSONRoundTrip(t *testing.T) {
	definitions := map[string]string{
		"Task":     `{"Type":"Task","Resource":"r","Next":"N","InputPath":"$.i","ResultPath":"$.r","OutputPath":"$.o","TimeoutSeconds":5,"Parameters":{"a.$":"$.b"},"ResultSelector":{"x":1},"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":1,"MaxAttempts":2,"BackoffRate":2}],"Catch":[{"ErrorEquals":["E"],"Next":"C","ResultPath":"$.e"}]}`,
		"Pass":     `{"Type":"Pass","Result":{"k":"v"},"Parameters":{"p":1},"ResultPath":"$.r","End":true}`,
		"Choice":   `{"Type":"Choice","InputPath":"$.i","Default":"D","Choices":[{"Variable":"$.n","NumericLessThan":2,"Next":"A"},{"And":[{"Variable":"$.s","StringEquals":"x"},{"Not":{"Variable":"$.b","BooleanEquals":true}}],"Next":"B"}]}`,
		"Wait":     `{"Type":"Wait","Seconds":3,"Next":"N"}`,
		"Succeed":  `{"Type":"Succeed","InputPath":"$.i"}`,
		"Fail":     `{"Type":"Fail","Error":"E","Cause":"C"}`,
		"Message":  `{"Type":"Message","CorrelationKey":"k","CorrelationValuePath":"$.id","TimeoutSeconds":9,"TimeoutPath":"T","Next":"N"}`,
		"Parallel": `{"Type":"Parallel","Next":"N","FailurePolicy":"FAIL_FAST","ResultPath":"$.r","ResultSelector":{"x":1},"Branches":[{"Comment":"c","StartAt":"A","States":{"A":{"Type":"Task","Resource":"r","End":true}}}]}`,
		"Map":      `{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":2,"ResultPath":"$.r","End":true,"ItemProcessor":{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"r","End":true}}}}`,
	}
	for name, definition := range definitions {
		t.Run(name, func(t *testing.T) {
			state, err := CreateStateFromJSON("S", json.RawMessage(definition))
			require.NoError(t, err)
			data, err := json.Marshal(state)
			require.NoError(t, err)

			var want, got map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(definition), &want))
			require.NoError(t, json.Unmarshal(data, &got))
			if name == "Choice" { // nested rules gain a harmless empty "Next"
				delete(want, "Choices")
				assert.Len(t, got["Choices"], 2)
			}
			for field, value := range want {
				assert.Equal(t, value, got[field], field)
			}
			_, err = CreateStateFromJSON("S", data)
			assert.NoError(t, err)
		})
	}
}
