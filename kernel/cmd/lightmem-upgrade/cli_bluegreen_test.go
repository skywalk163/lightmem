package main

import "testing"

func TestCLIParseBlueGreenConfigFlag(t *testing.T) {
	pa, err := parseArgs([]string{"apply", "--source", "/tmp/src", "--bluegreen-config", "/tmp/bg.json"})
	if err != nil || pa.opts.BlueGreenConfig != "/tmp/bg.json" {
		t.Fatalf("apply --bluegreen-config parse: %+v err=%v", pa.opts, err)
	}
	pa, err = parseArgs([]string{"rollback", "op-20261224t010203z-abcdef", "--bluegreen-config", "/tmp/bg.json"})
	if err != nil || pa.opts.BlueGreenConfig != "/tmp/bg.json" {
		t.Fatalf("rollback --bluegreen-config parse: %+v err=%v", pa.opts, err)
	}
	if _, err := parseArgs([]string{"plan", "--source", "/tmp/src", "--bluegreen-config", "/tmp/bg.json"}); err == nil {
		t.Fatal("plan must reject --bluegreen-config")
	}
}
