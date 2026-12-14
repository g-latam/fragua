package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunCLI(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		wantExitCode   int
		wantStdoutPart string
		wantStderrPart string
	}{
		{
			name:           "version command prints version and phase",
			args:           []string{"version"},
			wantExitCode:   0,
			wantStdoutPart: "fragua",
		},
		{
			name:           "help command prints usage",
			args:           []string{"help"},
			wantExitCode:   0,
			wantStdoutPart: "Usage: fragua",
		},
		{
			name:           "no arguments returns usage error",
			args:           nil,
			wantExitCode:   2,
			wantStderrPart: "Usage: fragua",
		},
		{
			name:           "unknown command returns usage error",
			args:           []string{"unknown-cmd"},
			wantExitCode:   2,
			wantStderrPart: "unknown command",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			gotCode := run(tt.args, &stdout, &stderr)

			if gotCode != tt.wantExitCode {
				t.Errorf("exit code = %d, want %d (stdout=%q stderr=%q)", gotCode, tt.wantExitCode, stdout.String(), stderr.String())
			}
			if tt.wantStdoutPart != "" && !strings.Contains(stdout.String(), tt.wantStdoutPart) {
				t.Errorf("stdout = %q, want substring %q", stdout.String(), tt.wantStdoutPart)
			}
			if tt.wantStderrPart != "" && !strings.Contains(stderr.String(), tt.wantStderrPart) {
				t.Errorf("stderr = %q, want substring %q", stderr.String(), tt.wantStderrPart)
			}
		})
	}
}
