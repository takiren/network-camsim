package main

import (
	"bytes"
	"testing"
)

func TestVersionCommand(t *testing.T) {
	orig := version
	t.Cleanup(func() { version = orig })
	version = "1.2.3-test"

	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"version"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got, want := out.String(), "camsim 1.2.3-test\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestVersionCommandRejectsArgs(t *testing.T) {
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"version", "extra"})

	if err := cmd.Execute(); err == nil {
		t.Fatal("Execute() error = nil, want error for extra args")
	}
}
