package engine

import (
	"agentflow/internal/domain"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

var commandExitCodePattern = regexp.MustCompile(`(?:exit status|exit)\s+([0-9]+)`)

// verificationExitCode preserves the exit status across local, Docker and
// Runner execution. Runner failures cross an API boundary and therefore carry
// the status in their error text rather than as an exec.ExitError.
func verificationExitCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), true
	}
	match := commandExitCodePattern.FindStringSubmatch(strings.ToLower(err.Error()))
	if len(match) != 2 {
		return 0, false
	}
	code, convErr := strconv.Atoi(match[1])
	return code, convErr == nil
}

func verificationFailureAction(gate domain.VerificationGate, fallback string, err error) string {
	if gate.InconclusiveExitCode > 0 {
		if code, ok := verificationExitCode(err); ok && code == gate.InconclusiveExitCode {
			switch strings.ToLower(strings.TrimSpace(gate.OnInconclusive)) {
			case "fail":
				return "fail"
			default:
				return "human"
			}
		}
	}
	return fallback
}
