package main

import "testing"

func TestParseArgs(t *testing.T) {
	opts, err := parseArgs([]string{
		"--config", "/tmp/config.env",
		"--set", "PORT=18792",
		"--set", "NVIDIA_API_KEY=test",
		"--notui",
		"embedded",
	})
	if err != nil {
		t.Fatal(err)
	}
	if opts.configPath != "/tmp/config.env" || opts.command != "embedded" || !opts.noTUI {
		t.Fatalf("unexpected options: %+v", opts)
	}
	if opts.overrides["PORT"] != "18792" || opts.overrides["NVIDIA_API_KEY"] != "test" {
		t.Fatalf("unexpected overrides: %+v", opts.overrides)
	}
	if _, err := parseArgs([]string{"--set", "INVALID"}); err == nil {
		t.Fatal("expected error for malformed --set")
	}
	plain, err := parseArgs(nil)
	if err != nil || plain.noTUI || plain.command != "" {
		t.Fatalf("default must enable TUI: %+v %v", plain, err)
	}
}
