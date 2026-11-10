package brainapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const MaxWorkflowArgs = 128
const MaxWorkflowExecutionBytes = 64 * 1024

// Nil preserves image Cmd; a non-nil empty slice clears it. Do not use omitempty.
type WorkflowArgs []string

func (args *WorkflowArgs) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		*args = nil
		return nil
	}
	if len(data) == 0 || data[0] != '[' {
		return errors.New("workflow args must be an array of strings")
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if len(raw) > MaxWorkflowArgs {
		return fmt.Errorf("workflow args must contain at most %d entries", MaxWorkflowArgs)
	}
	result := make(WorkflowArgs, len(raw))
	for i, value := range raw {
		if len(value) == 0 || value[0] != '"' {
			return errors.New("workflow args must contain only strings")
		}
		if err := json.Unmarshal(value, &result[i]); err != nil {
			return err
		}
	}
	*args = result
	return nil
}

func ValidateWorkflowExecution(command *string, args WorkflowArgs) error {
	total := 0
	if command != nil {
		if strings.TrimSpace(*command) == "" {
			return errors.New("workflow command must name one executable")
		}
		if strings.ContainsRune(*command, 0) {
			return errors.New("workflow command cannot contain NUL")
		}
		total = len(*command) + 1
	}
	if len(args) > MaxWorkflowArgs {
		return fmt.Errorf("workflow args must contain at most %d entries", MaxWorkflowArgs)
	}
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return errors.New("workflow args cannot contain NUL")
		}
		total += len(arg) + 1
	}
	if total > MaxWorkflowExecutionBytes {
		return fmt.Errorf("workflow command and args must use at most %d bytes including separators", MaxWorkflowExecutionBytes)
	}
	return nil
}
