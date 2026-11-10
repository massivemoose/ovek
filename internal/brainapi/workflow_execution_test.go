package brainapi

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestWorkflowArgsPresenceAndStrictStrings(t *testing.T) {
	for _, input := range []string{`{}`, `{"args":null}`, `{"args":[]}`, `{"args":["","space value","λ","quote\"value"]}`} {
		var request UpsertWorkflowRequest
		if err := json.Unmarshal([]byte(input), &request); err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		if request.Args == nil && strings.Contains(string(encoded), `"args"`) {
			t.Fatal("default request should omit args for older Brain compatibility")
		}
		var roundtrip UpsertWorkflowRequest
		if err := json.Unmarshal(encoded, &roundtrip); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(request.Args, roundtrip.Args) {
			t.Fatalf("lost presence: %s %s", input, encoded)
		}
		if input == `{"args":[]}` && roundtrip.Args == nil {
			t.Fatal("empty args collapsed to omitted")
		}
	}
	for _, bad := range []string{`{"args":"abc"}`, `{"args":{}}`, `{"args":[null]}`, `{"args":[1]}`, `{"args":[true]}`} {
		var request UpsertWorkflowRequest
		if err := json.Unmarshal([]byte(bad), &request); err == nil {
			t.Fatalf("accepted non-string array %s", bad)
		}
	}
}

func TestWorkflowExecutionValidation(t *testing.T) {
	command := "/program with spaces"
	empty := ""
	nul := "/bad\x00command"
	for _, test := range []struct {
		name    string
		command *string
		args    WorkflowArgs
		invalid bool
	}{
		{name: "image defaults"}, {name: "empty args", args: WorkflowArgs{}}, {name: "empty argument", args: WorkflowArgs{""}}, {name: "literal executable", command: &command, args: WorkflowArgs{"'quoted'", "λ", "$(literal)"}},
		{name: "empty command", command: &empty, invalid: true}, {name: "NUL command", command: &nul, invalid: true}, {name: "NUL argument", args: WorkflowArgs{"a\x00b"}, invalid: true},
		{name: "argument count", args: make(WorkflowArgs, 129), invalid: true}, {name: "max argument count", args: make(WorkflowArgs, 128)},
		{name: "max bytes", args: WorkflowArgs{strings.Repeat("x", MaxWorkflowExecutionBytes-1)}}, {name: "too many bytes", args: WorkflowArgs{strings.Repeat("x", MaxWorkflowExecutionBytes)}, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateWorkflowExecution(test.command, test.args); (err != nil) != test.invalid {
				t.Fatalf("%v", err)
			}
		})
	}
}
